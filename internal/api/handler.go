// Package api — HTTP-слой приёма пожертвований.
package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"sync/atomic"
	"time"

	"github.com/filimonovadm/donation-payments/internal/donation"
)

const (
	maxBodyBytes   = 1 << 20
	maxKeyLen      = 255
	maxAmountMinor = 100_000_000
)

var (
	currencyRe = regexp.MustCompile(`^[A-Z]{3}$`)
	campaignRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
)

type Server struct {
	store        donation.Store
	log          *slog.Logger
	shuttingDown atomic.Bool
}

func New(store donation.Store, log *slog.Logger) *Server {
	return &Server{store: store, log: log}
}

// SetShuttingDown переводит /readyz в 503: балансировщик перестаёт слать новые запросы,
// пока уже принятые дорабатываются.
func (s *Server) SetShuttingDown() { s.shuttingDown.Store(true) }

func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.healthz)
	mux.HandleFunc("GET /readyz", s.readyz)
	mux.HandleFunc("POST /donations", s.createDonation)
	mux.HandleFunc("GET /donations/{id}", s.getDonation)
	return mux
}

func (s *Server) healthz(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, "ok")
}

func (s *Server) readyz(w http.ResponseWriter, r *http.Request) {
	if s.shuttingDown.Load() {
		writeError(w, http.StatusServiceUnavailable, "shutting down")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.store.Ping(ctx); err != nil {
		s.log.Warn("readiness check failed", "err", err)
		writeError(w, http.StatusServiceUnavailable, "storage unavailable")
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, "ok")
}

type createRequest struct {
	AmountMinor int64  `json:"amount_minor"`
	Currency    string `json:"currency"`
	CampaignID  string `json:"campaign_id"`
}

func (s *Server) createDonation(w http.ResponseWriter, r *http.Request) {
	key := r.Header.Get("Idempotency-Key")
	if key == "" || len(key) > maxKeyLen {
		writeError(w, http.StatusBadRequest, "Idempotency-Key header is required (max 255 chars)")
		return
	}

	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	dec.DisallowUnknownFields()
	var req createRequest
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if dec.Decode(&struct{}{}) != io.EOF {
		writeError(w, http.StatusBadRequest, "unexpected data after JSON body")
		return
	}
	if msg := validate(req); msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}

	n := donation.NewDonation{AmountMinor: req.AmountMinor, Currency: req.Currency, CampaignID: req.CampaignID}
	d, created, err := s.store.Create(r.Context(), key, requestHash(n), n)
	switch {
	case errors.Is(err, donation.ErrKeyReuse):
		writeError(w, http.StatusUnprocessableEntity, "Idempotency-Key was already used with a different request")
		return
	case err != nil:
		s.log.Error("create donation", "err", err)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}

	if created {
		writeJSON(w, http.StatusCreated, d)
		return
	}
	w.Header().Set("Idempotent-Replayed", "true")
	writeJSON(w, http.StatusOK, d)
}

func (s *Server) getDonation(w http.ResponseWriter, r *http.Request) {
	d, err := s.store.Get(r.Context(), r.PathValue("id"))
	switch {
	case errors.Is(err, donation.ErrNotFound):
		writeError(w, http.StatusNotFound, "donation not found")
	case err != nil:
		s.log.Error("get donation", "err", err)
		writeError(w, http.StatusInternalServerError, "internal error")
	default:
		writeJSON(w, http.StatusOK, d)
	}
}

func validate(r createRequest) string {
	switch {
	case r.AmountMinor <= 0 || r.AmountMinor > maxAmountMinor:
		return "amount_minor must be between 1 and 100000000"
	case !currencyRe.MatchString(r.Currency):
		return "currency must be a 3-letter uppercase code"
	case !campaignRe.MatchString(r.CampaignID):
		return "campaign_id must match [A-Za-z0-9_-]{1,64}"
	}
	return ""
}

// requestHash — отпечаток тела запроса. Нужен, чтобы отличить честный повтор
// от попытки использовать тот же ключ для другого платежа.
func requestHash(n donation.NewDonation) string {
	// The error is ignored on purpose: a struct of ints and strings
	// always marshals, json.Marshal fails only on channels, funcs and cycles.
	b, _ := json.Marshal(n)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
