// Package api is the HTTP layer that takes donations.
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
	"github.com/filimonovadm/donation-payments/internal/metrics"
	"github.com/filimonovadm/donation-payments/internal/webhook"
)

const (
	maxBodyBytes     = 1 << 20
	maxKeyLen        = 255
	maxAmountMinor   = 100_000_000
	webhookTolerance = 5 * time.Minute
	// A stopped database may not refuse connections: without a limit the
	// donor waits until their own client gives up.
	defaultDBTimeout = 3 * time.Second
)

var (
	currencyRe = regexp.MustCompile(`^[A-Z]{3}$`)
	campaignRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
)

type Server struct {
	store         donation.Store
	log           *slog.Logger
	webhookSecret []byte
	shuttingDown  atomic.Bool
	DBTimeout     time.Duration
}

// New: with an empty webhookSecret every webhook is refused.
func New(store donation.Store, log *slog.Logger, webhookSecret []byte) *Server {
	return &Server{store: store, log: log, webhookSecret: webhookSecret, DBTimeout: defaultDBTimeout}
}

func (s *Server) dbContext(r *http.Request) (context.Context, context.CancelFunc) {
	return context.WithTimeout(r.Context(), s.DBTimeout)
}

// dbError answers 503 when the database did not answer in time: a retry with
// the same key is safe. Other errors are 500.
func (s *Server) dbError(w http.ResponseWriter, log *slog.Logger, msg string, err error) {
	log.Error(msg, "err", err)
	if errors.Is(err, context.DeadlineExceeded) {
		w.Header().Set("Retry-After", "1")
		writeError(w, http.StatusServiceUnavailable, "database is not answering, retry with the same Idempotency-Key")
		return
	}
	writeError(w, http.StatusInternalServerError, "internal error")
}

// SetShuttingDown turns /readyz to 503.
func (s *Server) SetShuttingDown() { s.shuttingDown.Store(true) }

func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.healthz)
	mux.HandleFunc("GET /readyz", s.readyz)
	mux.HandleFunc("POST /donations", s.createDonation)
	mux.HandleFunc("GET /donations/{id}", s.getDonation)
	mux.HandleFunc("POST /webhooks/provider", s.providerWebhook)
	mux.Handle("GET /metrics", metrics.Handler())
	return metrics.Instrument(mux)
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

	n := donation.Input{AmountMinor: req.AmountMinor, Currency: req.Currency, CampaignID: req.CampaignID}
	ctx, cancel := s.dbContext(r)
	defer cancel()
	d, created, err := s.store.Create(ctx, key, requestHash(n), n)
	switch {
	case errors.Is(err, donation.ErrKeyReuse):
		writeError(w, http.StatusUnprocessableEntity, "Idempotency-Key was already used with a different request")
		return
	case err != nil:
		s.dbError(w, s.log, "create donation", err)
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
	ctx, cancel := s.dbContext(r)
	defer cancel()
	d, err := s.store.Get(ctx, r.PathValue("id"))
	switch {
	case errors.Is(err, donation.ErrNotFound):
		writeError(w, http.StatusNotFound, "donation not found")
	case err != nil:
		s.dbError(w, s.log, "get donation", err)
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

// requestHash tells a retry from another payment under the same key.
func requestHash(n donation.Input) string {
	b, _ := json.Marshal(n) // cannot fail for ints and strings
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

// providerWebhook: bad signature 401, new or repeated event 200,
// storage error 500 so the provider retries.
func (s *Server) providerWebhook(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		writeError(w, http.StatusBadRequest, "cannot read body")
		return
	}
	if err := webhook.Verify(s.webhookSecret, r.Header.Get(webhook.Header), body, time.Now(), webhookTolerance); err != nil {
		s.log.Warn("webhook rejected", "err", err)
		metrics.WebhookEvents.WithLabelValues("rejected").Inc()
		writeError(w, http.StatusUnauthorized, "invalid signature")
		return
	}
	var ev webhook.Event
	if err := json.Unmarshal(body, &ev); err != nil || ev.ID == "" || ev.IdempotencyKey == "" {
		writeError(w, http.StatusBadRequest, "invalid event")
		return
	}
	log := s.log.With("event_id", ev.ID, "type", ev.Type, "idempotency_key", ev.IdempotencyKey)

	var status donation.Status
	switch ev.Type {
	case webhook.TypeChargeSucceeded:
		status = donation.StatusSucceeded
	case webhook.TypeChargeDeclined:
		status = donation.StatusFailed
	default:
		log.Info("webhook ignored: unknown type")
		metrics.WebhookEvents.WithLabelValues("ignored").Inc()
		w.WriteHeader(http.StatusOK)
		return
	}

	ctx, cancel := s.dbContext(r)
	defer cancel()
	dup, changed, err := s.store.ApplyEvent(ctx, donation.ProviderEvent{
		ID: ev.ID, IdempotencyKey: ev.IdempotencyKey, Status: status, Payload: body,
	})
	if err != nil {
		metrics.WebhookEvents.WithLabelValues("error").Inc()
		s.dbError(w, log, "apply webhook", err) // the provider sends it again
		return
	}
	if dup {
		log.Info("webhook duplicate ignored")
		metrics.WebhookEvents.WithLabelValues("duplicate").Inc()
	} else {
		log.Info("webhook applied", "status_changed", changed)
		metrics.WebhookEvents.WithLabelValues("applied").Inc()
	}
	if changed {
		metrics.StatusChanges.WithLabelValues(string(status), "webhook").Inc()
	}
	w.WriteHeader(http.StatusOK)
}
