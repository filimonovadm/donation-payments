package mockprovider

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/filimonovadm/donation-payments/internal/webhook"
)

var hookSecret = []byte("hook-secret")

// receiver is a webhook endpoint that records what it got. It answers 500
// to the first failFirst requests.
type receiver struct {
	mu        sync.Mutex
	failFirst int
	requests  int
	events    []webhook.Event
	badSigs   int
}

func (rc *receiver) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	rc.mu.Lock()
	defer rc.mu.Unlock()
	rc.requests++
	if rc.requests <= rc.failFirst {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	if err := webhook.Verify(hookSecret, r.Header.Get(webhook.Header), body, time.Now(), time.Minute); err != nil {
		rc.badSigs++
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	var ev webhook.Event
	_ = json.Unmarshal(body, &ev)
	rc.events = append(rc.events, ev)
}

func (rc *receiver) got() []webhook.Event {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	return append([]webhook.Event(nil), rc.events...)
}

// waitEvents waits until n events arrived, then a little longer to catch extras.
func waitEvents(t *testing.T, rc *receiver, n int) []webhook.Event {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for len(rc.got()) < n && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	return rc.got()
}

func newHookServer(t *testing.T, cfg Config, rc *receiver) (*Server, *httptest.Server) {
	t.Helper()
	hook := httptest.NewServer(rc)
	t.Cleanup(hook.Close)
	cfg.WebhookURL = hook.URL
	cfg.WebhookSecret = hookSecret
	s := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	s.webhookRetry = 10 * time.Millisecond
	s.chance = func(p float64) bool { return p > 0 } // every configured fault happens
	ts := httptest.NewServer(s.Routes())
	t.Cleanup(ts.Close)
	return s, ts
}

func TestWebhook_SignedEventPerNewCharge(t *testing.T) {
	rc := &receiver{}
	_, ts := newHookServer(t, Config{}, rc)

	_, c := post(t, context.Background(), ts.URL, "k1", req1)
	post(t, context.Background(), ts.URL, "k1", req1) // replay: no new event

	evs := waitEvents(t, rc, 1)
	if len(evs) != 1 || rc.badSigs != 0 {
		t.Fatalf("got %d events and %d bad signatures, want 1 and 0", len(evs), rc.badSigs)
	}
	ev := evs[0]
	if ev.Type != webhook.TypeChargeSucceeded || ev.IdempotencyKey != "k1" || ev.ChargeID != c.ID || ev.ID == "" {
		t.Fatalf("unexpected event %+v for charge %s", ev, c.ID)
	}
}

func TestWebhook_DeclinedCharge(t *testing.T) {
	rc := &receiver{}
	_, ts := newHookServer(t, Config{DeclineRate: 1}, rc)
	post(t, context.Background(), ts.URL, "k1", req1)
	if evs := waitEvents(t, rc, 1); len(evs) != 1 || evs[0].Type != webhook.TypeChargeDeclined {
		t.Fatalf("got %+v, want one charge.declined", evs)
	}
}

func TestWebhook_RetriedUntilAccepted(t *testing.T) {
	rc := &receiver{failFirst: 2}
	_, ts := newHookServer(t, Config{}, rc)
	post(t, context.Background(), ts.URL, "k1", req1)
	if evs := waitEvents(t, rc, 1); len(evs) != 1 {
		t.Fatalf("got %d events after two 500s, want 1 (delivery must be retried)", len(evs))
	}
}

func TestWebhook_Delayed(t *testing.T) {
	rc := &receiver{}
	_, ts := newHookServer(t, Config{WebhookDelay: 300 * time.Millisecond}, rc)
	post(t, context.Background(), ts.URL, "k1", req1)
	time.Sleep(150 * time.Millisecond)
	if n := len(rc.got()); n != 0 {
		t.Fatalf("event arrived before WebhookDelay (%d events)", n)
	}
	if evs := waitEvents(t, rc, 1); len(evs) != 1 {
		t.Fatalf("got %d events after the delay, want 1", len(evs))
	}
}

// A duplicate is the same event: the receiver dedups by event_id.
func TestWebhook_DuplicateHasSameEventID(t *testing.T) {
	rc := &receiver{}
	_, ts := newHookServer(t, Config{WebhookDupRate: 1}, rc)
	post(t, context.Background(), ts.URL, "k1", req1)
	evs := waitEvents(t, rc, 2)
	if len(evs) != 2 || evs[0].ID != evs[1].ID {
		t.Fatalf("got %+v, want two copies with one event_id", evs)
	}
}
