package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/filimonovadm/donation-payments/internal/donation"
)

func newTestServer(t *testing.T) (*Server, http.Handler, *donation.Memory) {
	t.Helper()
	store := donation.NewMemory()
	s := New(store, slog.New(slog.NewTextHandler(io.Discard, nil)), webhookSecret)
	return s, s.Routes(), store
}

func post(h http.Handler, key, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/donations", strings.NewReader(body))
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

const okBody = `{"amount_minor":2500,"currency":"USD","campaign_id":"giving-tuesday"}`

func decode(t *testing.T, rec *httptest.ResponseRecorder) donation.Donation {
	t.Helper()
	var d donation.Donation
	if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil {
		t.Fatalf("decode: %v (%s)", err, rec.Body.String())
	}
	return d
}

func TestCreate_NewThenReplay(t *testing.T) {
	_, h, _ := newTestServer(t)

	first := post(h, "key-1", okBody)
	if first.Code != http.StatusCreated {
		t.Fatalf("first: want 201, got %d: %s", first.Code, first.Body.String())
	}
	second := post(h, "key-1", okBody)
	if second.Code != http.StatusOK {
		t.Fatalf("replay: want 200, got %d", second.Code)
	}
	if second.Header().Get("Idempotent-Replayed") != "true" {
		t.Fatal("replay must set Idempotent-Replayed: true")
	}
	if decode(t, first).ID != decode(t, second).ID {
		t.Fatal("replay must return the same donation id")
	}
}

func TestCreate_SameKeyDifferentBody(t *testing.T) {
	_, h, _ := newTestServer(t)
	post(h, "key-1", okBody)

	rec := post(h, "key-1", `{"amount_minor":9999,"currency":"USD","campaign_id":"giving-tuesday"}`)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("want 422, got %d", rec.Code)
	}
}

func TestCreate_DifferentKeysAreDifferentDonations(t *testing.T) {
	_, h, _ := newTestServer(t)
	a := decode(t, post(h, "key-a", okBody))
	b := decode(t, post(h, "key-b", okBody))
	if a.ID == b.ID {
		t.Fatal("different keys must create different donations")
	}
}

func TestCreate_Validation(t *testing.T) {
	_, h, _ := newTestServer(t)
	cases := map[string]struct{ key, body string }{
		"no key":             {"", okBody},
		"bad json":           {"k", `{`},
		"unknown field":      {"k", `{"amount_minor":1,"currency":"USD","campaign_id":"c","card":"4242"}`},
		"zero amount":        {"k", `{"amount_minor":0,"currency":"USD","campaign_id":"c"}`},
		"negative amount":    {"k", `{"amount_minor":-5,"currency":"USD","campaign_id":"c"}`},
		"huge amount":        {"k", `{"amount_minor":999999999999,"currency":"USD","campaign_id":"c"}`},
		"lowercase currency": {"k", `{"amount_minor":1,"currency":"usd","campaign_id":"c"}`},
		"bad campaign":       {"k", `{"amount_minor":1,"currency":"USD","campaign_id":"a b"}`},
		"trailing data":      {"k", okBody + `{}`},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			if rec := post(h, c.key, c.body); rec.Code != http.StatusBadRequest {
				t.Fatalf("want 400, got %d: %s", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestGet(t *testing.T) {
	_, h, _ := newTestServer(t)
	d := decode(t, post(h, "key-1", okBody))

	req := httptest.NewRequest(http.MethodGet, "/donations/"+d.ID, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || decode(t, rec).ID != d.ID {
		t.Fatalf("get: code=%d body=%s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/donations/does-not-exist", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("want 404, got %d", rec.Code)
	}
}

func TestReadyz(t *testing.T) {
	s, h, _ := newTestServer(t)
	get := func() int {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		return rec.Code
	}

	if c := get(); c != http.StatusOK {
		t.Fatalf("healthy: want 200, got %d", c)
	}
	s.SetShuttingDown()
	if c := get(); c != http.StatusServiceUnavailable {
		t.Fatalf("shutting down: want 503, got %d", c)
	}
}

func TestHealthz_IgnoresShutdown(t *testing.T) {
	s, h, _ := newTestServer(t)
	s.SetShuttingDown()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("liveness must stay 200 during shutdown, got %d", rec.Code)
	}
}

func TestMetrics_ServedAndCountRequests(t *testing.T) {
	_, h, _ := newTestServer(t)
	post(h, "metrics-k1", okBody)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/metrics: %d", rec.Code)
	}
	if want := `http_requests_total{code="201",route="POST /donations"}`; !strings.Contains(rec.Body.String(), want) {
		t.Fatalf("/metrics has no %s", want)
	}
}

// hangingStore answers nothing until ctx is done, like a database host that
// is gone without refusing connections.
type hangingStore struct{ donation.Store }

func (hangingStore) Create(ctx context.Context, _, _ string, _ donation.Input) (donation.Donation, bool, error) {
	<-ctx.Done()
	return donation.Donation{}, false, fmt.Errorf("begin: %w", ctx.Err())
}

func (hangingStore) Get(ctx context.Context, _ string) (donation.Donation, error) {
	<-ctx.Done()
	return donation.Donation{}, fmt.Errorf("get: %w", ctx.Err())
}

func TestDatabaseNotAnswering_FastRetryableAnswer(t *testing.T) {
	s := New(hangingStore{donation.NewMemory()}, slog.New(slog.NewTextHandler(io.Discard, nil)), webhookSecret)
	s.DBTimeout = 50 * time.Millisecond
	h := s.Routes()

	for name, req := range map[string]*http.Request{
		"create": func() *http.Request {
			r := httptest.NewRequest(http.MethodPost, "/donations", strings.NewReader(okBody))
			r.Header.Set("Idempotency-Key", "k1")
			return r
		}(),
		"get": httptest.NewRequest(http.MethodGet, "/donations/abc", nil),
	} {
		t.Run(name, func(t *testing.T) {
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				done <- rec
			}()
			select {
			case rec := <-done:
				if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
					t.Fatalf("got %d, Retry-After %q; want 503 with Retry-After", rec.Code, rec.Header().Get("Retry-After"))
				}
			case <-time.After(time.Second):
				t.Fatal("no answer within 1s: the request waits for the database without a limit")
			}
		})
	}
}

// If readiness followed the database, an outage would empty the Service: donors would get refused
// connections, and the API would not count them in its SLI.
func TestDatabaseNotAnswering_PodStaysReady(t *testing.T) {
	s := New(hangingStore{donation.NewMemory()}, slog.New(slog.NewTextHandler(io.Discard, nil)), webhookSecret)
	s.DBTimeout = 50 * time.Millisecond
	h := s.Routes()

	done := make(chan int, 1)
	go func() {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		done <- rec.Code
	}()
	select {
	case c := <-done:
		if c != http.StatusOK {
			t.Fatalf("/readyz with the database down: got %d, want 200", c)
		}
	case <-time.After(time.Second):
		t.Fatal("/readyz waits for the database")
	}
}
