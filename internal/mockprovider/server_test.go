package mockprovider

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func newTestServer(cfg Config) (*Server, *httptest.Server) {
	s := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ts := httptest.NewServer(s.Routes())
	return s, ts
}

// newFaultSwitchServer makes every fault with a non-zero rate happen while
// the returned switch is on, and never while it is off. The switch is
// atomic because the server reads it from its request goroutines.
func newFaultSwitchServer(cfg Config) (*Server, *httptest.Server, *atomic.Bool) {
	on := &atomic.Bool{}
	on.Store(true)
	s := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	s.chance = func(p float64) bool { return p > 0 && on.Load() }
	return s, httptest.NewServer(s.Routes()), on
}

func post(t *testing.T, ctx context.Context, url, key string, req ChargeRequest) (*http.Response, Charge) {
	t.Helper()
	body, _ := json.Marshal(req)
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, url+"/charges", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Idempotency-Key", key)
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		return nil, Charge{}
	}
	defer resp.Body.Close()
	var c Charge
	_ = json.NewDecoder(resp.Body).Decode(&c)
	return resp, c
}

var req1 = ChargeRequest{DonationID: "d1", AmountMinor: 1000, Currency: "EUR"}

func TestCharge_SameKeyChargesOnce(t *testing.T) {
	s, ts := newTestServer(Config{})
	defer ts.Close()

	resp1, c1 := post(t, context.Background(), ts.URL, "k1", req1)
	resp2, c2 := post(t, context.Background(), ts.URL, "k1", req1)
	if resp1.StatusCode != 200 || resp2.StatusCode != 200 {
		t.Fatalf("status %d, %d", resp1.StatusCode, resp2.StatusCode)
	}
	if c1.ID == "" || c1.ID != c2.ID {
		t.Fatalf("charge ids %q and %q, want the same", c1.ID, c2.ID)
	}
	if resp2.Header.Get("Idempotent-Replayed") != "true" {
		t.Fatal("second answer is not marked as replayed")
	}
	if n := len(s.charges); n != 1 {
		t.Fatalf("want 1 charge, got %d", n)
	}
}

func TestCharge_ConcurrentSameKeyChargesOnce(t *testing.T) {
	s, ts := newTestServer(Config{})
	defer ts.Close()

	var wg sync.WaitGroup
	ids := make([]string, 30)
	for i := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, c := post(t, context.Background(), ts.URL, "k1", req1)
			ids[i] = c.ID
		}()
	}
	wg.Wait()
	for _, id := range ids {
		if id != ids[0] {
			t.Fatalf("different charge ids for one key: %q vs %q", id, ids[0])
		}
	}
	if n := len(s.charges); n != 1 {
		t.Fatalf("want 1 charge, got %d", n)
	}
}

func TestCharge_SameKeyDifferentRequestIs422(t *testing.T) {
	_, ts := newTestServer(Config{})
	defer ts.Close()

	post(t, context.Background(), ts.URL, "k1", req1)
	other := req1
	other.AmountMinor = 5000
	resp, _ := post(t, context.Background(), ts.URL, "k1", other)
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("status %d, want 422", resp.StatusCode)
	}
}

func TestCharge_Faults(t *testing.T) {
	t.Run("503 charges nothing", func(t *testing.T) {
		s, ts := newTestServer(Config{ErrorRate: 1})
		defer ts.Close()
		resp, _ := post(t, context.Background(), ts.URL, "k1", req1)
		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("status %d, want 503", resp.StatusCode)
		}
		if len(s.charges) != 0 {
			t.Fatal("a charge was made on 503")
		}
	})
	t.Run("decline is final for the key", func(t *testing.T) {
		_, ts, faults := newFaultSwitchServer(Config{DeclineRate: 1})
		defer ts.Close()
		_, c := post(t, context.Background(), ts.URL, "k1", req1)
		if c.Status != StatusDeclined {
			t.Fatalf("status %q, want declined", c.Status)
		}
		faults.Store(false) // a retry must not turn it into a success
		_, c = post(t, context.Background(), ts.URL, "k1", req1)
		if c.Status != StatusDeclined {
			t.Fatalf("replay status %q, want declined", c.Status)
		}
	})
	t.Run("timeout: charged, answer lost, replay tells the truth", func(t *testing.T) {
		s, ts, faults := newFaultSwitchServer(Config{TimeoutRate: 1, HangFor: time.Minute})
		defer ts.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		if resp, _ := post(t, ctx, ts.URL, "k1", req1); resp != nil {
			t.Fatalf("want the client to time out, got status %d", resp.StatusCode)
		}
		s.mu.Lock()
		charged := s.charges["k1"]
		s.mu.Unlock()
		if charged.Status != StatusSucceeded {
			t.Fatal("the charge was not made before the hang")
		}

		faults.Store(false)
		_, c := post(t, context.Background(), ts.URL, "k1", req1)
		if c.ID != charged.ID {
			t.Fatalf("replay charge id %q, want %q", c.ID, charged.ID)
		}
	})
}

func TestListCharges(t *testing.T) {
	_, ts := newTestServer(Config{})
	defer ts.Close()
	_, c1 := post(t, context.Background(), ts.URL, "k1", req1)
	post(t, context.Background(), ts.URL, "k1", req1) // replay: still one charge
	_, c2 := post(t, context.Background(), ts.URL, "k2", ChargeRequest{DonationID: "d2", AmountMinor: 1, Currency: "EUR"})

	resp, err := http.Get(ts.URL + "/charges")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var got []record
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	byKey := map[string]string{}
	for _, r := range got {
		byKey[r.Key] = r.ID
	}
	if len(got) != 2 || byKey["k1"] != c1.ID || byKey["k2"] != c2.ID {
		t.Fatalf("got %+v, want k1=%s and k2=%s", got, c1.ID, c2.ID)
	}
}
