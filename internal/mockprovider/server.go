// Package mockprovider is a fake payment provider that honours idempotency
// keys, with faults set in Config.
package mockprovider

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	mrand "math/rand/v2"
	"net/http"
	"os"
	"sync"
	"time"
)

type Config struct {
	Latency time.Duration
	// ErrorRate: 503 before charging.
	ErrorRate   float64
	DeclineRate float64
	// TimeoutRate: charge, then hold the answer for HangFor.
	TimeoutRate float64
	HangFor     time.Duration

	WebhookURL     string
	WebhookSecret  []byte
	WebhookDupRate float64
	// WebhookDelay lets events arrive after our call timed out.
	WebhookDelay time.Duration
}

type ChargeRequest struct {
	DonationID  string `json:"donation_id"`
	AmountMinor int64  `json:"amount_minor"`
	Currency    string `json:"currency"`
}

type Charge struct {
	ID          string `json:"id"`
	Status      string `json:"status"` // "succeeded" or "declined"
	DonationID  string `json:"donation_id"`
	AmountMinor int64  `json:"amount_minor"`
	Currency    string `json:"currency"`
	// Created is zero for charges journaled before it existed.
	Created time.Time `json:"created"`
}

const (
	StatusSucceeded = "succeeded"
	StatusDeclined  = "declined"
)

type Server struct {
	cfg          Config
	log          *slog.Logger
	chance       func(p float64) bool // tests replace it
	webhookRetry time.Duration

	mu      sync.Mutex
	charges map[string]Charge
	file    *os.File
}

// errKeyReused means the key was used before with a different request.
var errKeyReused = errors.New("idempotency key reused with a different request")

func New(cfg Config, log *slog.Logger) *Server {
	return &Server{
		cfg:          cfg,
		log:          log,
		chance:       func(p float64) bool { return mrand.Float64() < p },
		webhookRetry: 500 * time.Millisecond,
		charges:      map[string]Charge{},
	}
}

func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	})
	mux.HandleFunc("POST /charges", s.createCharge)
	mux.HandleFunc("GET /charges/{key}", s.getCharge)
	mux.HandleFunc("GET /charges", s.listCharges)
	return mux
}

func (s *Server) createCharge(w http.ResponseWriter, r *http.Request) {
	key := r.Header.Get("Idempotency-Key")
	if key == "" {
		writeError(w, http.StatusBadRequest, "Idempotency-Key header is required")
		return
	}
	var req ChargeRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	log := s.log.With("idempotency_key", key, "donation_id", req.DonationID)

	if !wait(r.Context(), s.cfg.Latency) {
		return // the client is gone
	}
	if s.chance(s.cfg.ErrorRate) {
		log.Info("fault: 503 before charging")
		writeError(w, http.StatusServiceUnavailable, "temporarily unavailable")
		return
	}

	c, replayed, err := s.chargeOnce(key, req)
	if errors.Is(err, errKeyReused) {
		writeError(w, http.StatusUnprocessableEntity, "Idempotency-Key was already used with a different request")
		return
	}
	if err != nil {
		log.Error("cannot save charge", "err", err)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	if replayed {
		log.Info("replayed charge", "charge_id", c.ID, "status", c.Status)
	} else {
		log.Info("new charge", "charge_id", c.ID, "status", c.Status)
		s.notify(key, c) // before the timeout fault, like a real provider
	}

	if s.chance(s.cfg.TimeoutRate) {
		log.Info("fault: charge done, holding the answer", "hang_for", s.cfg.HangFor)
		if !wait(r.Context(), s.cfg.HangFor) {
			return
		}
	}
	if replayed {
		w.Header().Set("Idempotent-Replayed", "true")
	}
	writeJSON(w, http.StatusOK, c)
}

// getCharge: 200 with the charge or 404; faults apply here too.
func (s *Server) getCharge(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	if !wait(r.Context(), s.cfg.Latency) {
		return
	}
	if s.chance(s.cfg.ErrorRate) {
		writeError(w, http.StatusServiceUnavailable, "temporarily unavailable")
		return
	}
	s.mu.Lock()
	c, found := s.charges[key]
	s.mu.Unlock()
	if !found {
		writeError(w, http.StatusNotFound, "no charge with this Idempotency-Key")
		return
	}
	writeJSON(w, http.StatusOK, c)
}

// listCharges is the settlement report; no faults. ?since=RFC3339 keeps
// charges created at or after it.
func (s *Server) listCharges(w http.ResponseWriter, r *http.Request) {
	var since time.Time
	if v := r.URL.Query().Get("since"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			writeError(w, http.StatusBadRequest, "since must be RFC3339")
			return
		}
		since = t
	}
	s.mu.Lock()
	out := make([]record, 0, len(s.charges))
	for key, c := range s.charges {
		if !since.IsZero() && c.Created.Before(since) {
			continue
		}
		out = append(out, record{Key: key, Charge: c})
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, out)
}

// chargeOnce checks and inserts under one lock. A new charge is journaled
// before it goes to memory; if saving fails it does not exist.
func (s *Server) chargeOnce(key string, req ChargeRequest) (c Charge, replayed bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c, found := s.charges[key]; found {
		if c.DonationID != req.DonationID || c.AmountMinor != req.AmountMinor || c.Currency != req.Currency {
			return Charge{}, false, errKeyReused
		}
		return c, true, nil
	}
	status := StatusSucceeded
	if s.chance(s.cfg.DeclineRate) {
		status = StatusDeclined
	}
	c = Charge{
		ID:          newChargeID(),
		Status:      status,
		DonationID:  req.DonationID,
		AmountMinor: req.AmountMinor,
		Currency:    req.Currency,
		Created:     time.Now().UTC(),
	}
	if err := s.save(key, c); err != nil {
		return Charge{}, false, err
	}
	s.charges[key] = c
	return c, false, nil
}

func wait(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return true
	}
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

func newChargeID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b) // crypto/rand.Read never returns an error
	return "ch_" + hex.EncodeToString(b)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
