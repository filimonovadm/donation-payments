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
	"io"
	"log/slog"
	mrand "math/rand/v2"
	"net/http"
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

	mu sync.Mutex
	// Charges by idempotency key. In memory: a restart forgets them, which
	// a real provider never does. Good enough for a local mock.
	charges map[string]Charge
}

func New(cfg Config, log *slog.Logger) *Server {
	return &Server{
		cfg:     cfg,
		log:     log,
		chance:  func(p float64) bool { return mrand.Float64() < p },
		charges: map[string]Charge{},
	}
}

func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	})
	mux.HandleFunc("POST /charges", s.createCharge)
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

	c, replayed, ok := s.chargeOnce(key, req)
	if !ok {
		writeError(w, http.StatusUnprocessableEntity, "Idempotency-Key was already used with a different request")
		return
	}
	if replayed {
		log.Info("replayed charge", "charge_id", c.ID, "status", c.Status)
	} else {
		log.Info("new charge", "charge_id", c.ID, "status", c.Status)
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

// chargeOnce returns the charge for key, creating it on first use.
// ok is false if the key was used before with a different request.
// The check and the insert happen under one lock, so two concurrent
// requests with the same key create one charge.
func (s *Server) chargeOnce(key string, req ChargeRequest) (c Charge, replayed, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c, found := s.charges[key]; found {
		same := c.DonationID == req.DonationID && c.AmountMinor == req.AmountMinor && c.Currency == req.Currency
		return c, true, same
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
	s.charges[key] = c
	return c, false, true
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
