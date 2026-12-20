package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/filimonovadm/donation-payments/internal/donation"
	"github.com/filimonovadm/donation-payments/internal/metrics"
	"github.com/filimonovadm/donation-payments/internal/webhook"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

var webhookSecret = []byte("test-webhook-secret")

func sendWebhook(h http.Handler, secret []byte, signedAt time.Time, ev webhook.Event) *httptest.ResponseRecorder {
	body, _ := json.Marshal(ev)
	req := httptest.NewRequest(http.MethodPost, "/webhooks/provider", strings.NewReader(string(body)))
	req.Header.Set(webhook.Header, webhook.Sign(secret, signedAt, body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// newDonation creates a pending donation under key and returns its ID.
func newDonation(t *testing.T, h http.Handler, key string) string {
	t.Helper()
	rec := post(h, key, okBody)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	return decode(t, rec).ID
}

func statusOf(t *testing.T, store *donation.Memory, id string) donation.Status {
	t.Helper()
	d, err := store.Get(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return d.Status
}

func TestWebhook_AppliedOnceAndRepeatIsNoop(t *testing.T) {
	_, h, store := newTestServer(t)
	id := newDonation(t, h, "k1")
	ev := webhook.Event{ID: "ev1", Type: webhook.TypeChargeSucceeded, IdempotencyKey: "k1", ChargeID: "ch_1"}
	byWebhook := metrics.StatusChanges.WithLabelValues("succeeded", "webhook")
	before := testutil.ToFloat64(byWebhook)

	if rec := sendWebhook(h, webhookSecret, time.Now(), ev); rec.Code != http.StatusOK {
		t.Fatalf("status %d, want 200", rec.Code)
	}
	if got := statusOf(t, store, id); got != donation.StatusSucceeded {
		t.Fatalf("donation %q, want succeeded", got)
	}
	// The provider retries: same event, same answer, no change.
	if rec := sendWebhook(h, webhookSecret, time.Now(), ev); rec.Code != http.StatusOK {
		t.Fatalf("repeat: status %d, want 200 (else the provider retries forever)", rec.Code)
	}
	if d := testutil.ToFloat64(byWebhook) - before; d != 1 {
		t.Fatalf("status changes by webhook +%v, want +1 (the repeat changed nothing)", d)
	}
}

func TestWebhook_DeclinedFails(t *testing.T) {
	_, h, store := newTestServer(t)
	id := newDonation(t, h, "k1")
	ev := webhook.Event{ID: "ev1", Type: webhook.TypeChargeDeclined, IdempotencyKey: "k1"}
	if rec := sendWebhook(h, webhookSecret, time.Now(), ev); rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	if got := statusOf(t, store, id); got != donation.StatusFailed {
		t.Fatalf("donation %q, want failed", got)
	}
}

// Anyone can POST to the endpoint: without the secret it must change nothing.
func TestWebhook_RefusedWithoutValidSignature(t *testing.T) {
	ev := webhook.Event{ID: "ev1", Type: webhook.TypeChargeSucceeded, IdempotencyKey: "k1"}
	cases := []struct {
		name     string
		secret   []byte
		signedAt time.Time
	}{
		{"other secret", []byte("guessed"), time.Now()},
		{"replayed an hour later", webhookSecret, time.Now().Add(-time.Hour)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, h, store := newTestServer(t)
			id := newDonation(t, h, "k1")
			if rec := sendWebhook(h, tc.secret, tc.signedAt, ev); rec.Code != http.StatusUnauthorized {
				t.Fatalf("status %d, want 401", rec.Code)
			}
			if got := statusOf(t, store, id); got != donation.StatusPending {
				t.Fatalf("donation %q after a refused webhook, want pending", got)
			}
		})
	}
}

// A 500 makes the provider send the event again; a 200 would lose it.
func TestWebhook_StorageErrorIs500(t *testing.T) {
	_, h, store := newTestServer(t)
	newDonation(t, h, "k1")
	store.ApplyErr = errors.New("database is down")
	ev := webhook.Event{ID: "ev1", Type: webhook.TypeChargeSucceeded, IdempotencyKey: "k1"}
	if rec := sendWebhook(h, webhookSecret, time.Now(), ev); rec.Code != http.StatusInternalServerError {
		t.Fatalf("status %d, want 500", rec.Code)
	}
}

func TestWebhook_UnknownTypeIsAcceptedAndIgnored(t *testing.T) {
	_, h, store := newTestServer(t)
	id := newDonation(t, h, "k1")
	ev := webhook.Event{ID: "ev1", Type: "charge.refund_requested", IdempotencyKey: "k1"}
	if rec := sendWebhook(h, webhookSecret, time.Now(), ev); rec.Code != http.StatusOK {
		t.Fatalf("status %d, want 200", rec.Code)
	}
	if got := statusOf(t, store, id); got != donation.StatusPending {
		t.Fatalf("donation %q, want pending", got)
	}
}
