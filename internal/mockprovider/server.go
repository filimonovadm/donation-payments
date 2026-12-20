// Package mockprovider is a fake payment provider for local runs and chaos
// tests. Like a real one, it remembers idempotency keys: a repeated request
// with the same key returns the same charge and never charges twice.
// Its faults (latency, 5xx, declines, timeouts) are set in Config.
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
	// Latency is added to every charge request.
	Latency time.Duration
	// ErrorRate is the share of requests answered with 503 before anything
	// is charged. Retrying them with the same key is safe.
	ErrorRate float64
	// DeclineRate is the share of new charges that are declined. Final.
	DeclineRate float64
	// TimeoutRate is the share of requests where the charge is made (or
	// replayed) but the answer is held for HangFor. The client gives up
	// first and does not know whether the money was taken.
	TimeoutRate float64
	HangFor     time.Duration

	// WebhookURL receives a signed event for every new charge; empty: none.
	WebhookURL    string
	WebhookSecret []byte
	// WebhookDupRate is the share of events sent twice.
	WebhookDupRate float64
	// WebhookDelay holds every event back before the first try, as real
	// providers often do: the event then comes after our call timed out.
	WebhookDelay time.Duration
}

// ChargeRequest is what the client sends to POST /charges.
type ChargeRequest struct {
	DonationID  string `json:"donation_id"`
	AmountMinor int64  `json:"amount_minor"`
	Currency    string `json:"currency"`
}

// Charge is the provider's record of one payment.
type Charge struct {
	ID          string `json:"id"`
	Status      string `json:"status"` // "succeeded" or "declined"
	DonationID  string `json:"donation_id"`
	AmountMinor int64  `json:"amount_minor"`
	Currency    string `json:"currency"`
}

const (
	StatusSucceeded = "succeeded"
	StatusDeclined  = "declined"
)

type Server struct {
	cfg Config
	log *slog.Logger
	// chance returns true with probability p; tests replace it.
	chance func(p float64) bool
	// webhookRetry is the first pause before a webhook is sent again.
	webhookRetry time.Duration

	mu sync.Mutex
	// Charges by idempotency key. Without a journal file (see UseFile) they
	// live only in memory and a restart forgets them.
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
		// Before the timeout fault: the webhook may arrive while the
		// client still waits for (or has given up on) this answer.
		s.notify(key, c)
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

// getCharge answers "what happened to the charge with this key?":
// 200 with the charge, or 404 if there is none (nothing was charged).
// Latency and 503s apply here too, like on any real API call.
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

// listCharges returns every charge with its idempotency key: the
// provider's side of a full reconciliation (a "settlement report").
// No faults here: it is a tool for checking, not a client call.
func (s *Server) listCharges(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	out := make([]record, 0, len(s.charges))
	for key, c := range s.charges {
		out = append(out, record{Key: key, Charge: c})
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, out)
}

// chargeOnce returns the charge for key, creating it on first use.
// The check and the insert happen under one lock, so two concurrent
// requests with the same key create one charge. A new charge is saved to
// the journal before it is put in memory: if saving fails, the charge does
// not exist and the client gets a 500.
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
	}
	if err := s.save(key, c); err != nil {
		return Charge{}, false, err
	}
	s.charges[key] = c
	return c, false, nil
}

// wait sleeps for d and reports false if the request was cancelled first.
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
