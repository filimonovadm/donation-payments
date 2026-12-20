package payment

import (
	"github.com/filimonovadm/donation-payments/internal/metrics"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/filimonovadm/donation-payments/internal/donation"
)

// scriptProvider returns the errors from results in order, then nil.
type scriptProvider struct {
	mu      sync.Mutex
	results []error
	calls   int
	gate    chan struct{} // if set, Charge waits for it
}

func (p *scriptProvider) Charge(ctx context.Context, _ string, _ donation.Donation) error {
	if p.gate != nil {
		<-p.gate
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	if len(p.results) == 0 {
		return nil
	}
	err := p.results[0]
	p.results = p.results[1:]
	return err
}

type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time          { return c.t }
func (c *fakeClock) advance(d time.Duration) { c.t = c.t.Add(d) }

var errDown = errors.New("503")

func newTestBreaker(p Provider) (*Breaker, *fakeClock) {
	clock := &fakeClock{t: time.Unix(0, 0)}
	b := NewBreaker(p, 3, 30*time.Second, slog.New(slog.NewTextHandler(io.Discard, nil)))
	b.now = clock.now
	return b, clock
}

func charge(b *Breaker) error {
	return b.Charge(context.Background(), "k", donation.Donation{ID: "d"})
}

func TestBreaker_OpensAfterThresholdAndStopsCalls(t *testing.T) {
	p := &scriptProvider{results: []error{errDown, errDown, errDown}}
	b, _ := newTestBreaker(p)

	for range 3 {
		if err := charge(b); !errors.Is(err, errDown) {
			t.Fatalf("want provider error, got %v", err)
		}
	}
	for range 5 {
		if err := charge(b); !errors.Is(err, ErrBreakerOpen) {
			t.Fatalf("want ErrBreakerOpen, got %v", err)
		}
	}
	if p.calls != 3 {
		t.Fatalf("provider called %d times, want 3: an open breaker must not call it", p.calls)
	}
}

func TestBreaker_OnlyFailuresInARowCount(t *testing.T) {
	// 2 failures, a decline, 2 failures, a success, 2 failures: never 3 in a row.
	p := &scriptProvider{results: []error{errDown, errDown, ErrDeclined, errDown, errDown, nil, errDown, errDown}}
	b, _ := newTestBreaker(p)
	for range 8 {
		if err := charge(b); errors.Is(err, ErrBreakerOpen) {
			t.Fatal("breaker opened, but there were never 3 failures in a row")
		}
	}
}

func TestBreaker_HalfOpenTrial(t *testing.T) {
	t.Run("trial succeeds: closed", func(t *testing.T) {
		p := &scriptProvider{results: []error{errDown, errDown, errDown}}
		b, clock := newTestBreaker(p)
		for range 3 {
			_ = charge(b)
		}
		clock.advance(29 * time.Second)
		if err := charge(b); !errors.Is(err, ErrBreakerOpen) {
			t.Fatalf("before OpenFor: want ErrBreakerOpen, got %v", err)
		}
		clock.advance(time.Second)
		if err := charge(b); err != nil {
			t.Fatalf("trial: want success, got %v", err)
		}
		if err := charge(b); err != nil {
			t.Fatalf("after trial: want closed breaker, got %v", err)
		}
	})
	t.Run("trial fails: open again", func(t *testing.T) {
		p := &scriptProvider{results: []error{errDown, errDown, errDown, errDown}}
		b, clock := newTestBreaker(p)
		for range 3 {
			_ = charge(b)
		}
		clock.advance(30 * time.Second)
		if err := charge(b); !errors.Is(err, errDown) {
			t.Fatalf("trial: want provider error, got %v", err)
		}
		if err := charge(b); !errors.Is(err, ErrBreakerOpen) {
			t.Fatalf("after failed trial: want ErrBreakerOpen, got %v", err)
		}
	})
}

// While the trial call runs, other calls are refused: one probe, not a flood.
func TestBreaker_OneTrialAtATime(t *testing.T) {
	p := &scriptProvider{results: []error{errDown, errDown, errDown}}
	b, clock := newTestBreaker(p)
	for range 3 {
		_ = charge(b)
	}
	clock.advance(30 * time.Second)

	p.gate = make(chan struct{})
	trialDone := make(chan error, 1)
	go func() { trialDone <- charge(b) }()
	// Wait until the trial has passed allow() and is inside the provider.
	for {
		b.mu.Lock()
		half := b.state == stateHalfOpen
		b.mu.Unlock()
		if half {
			break
		}
		time.Sleep(time.Millisecond)
	}
	// Run the second call aside: if the breaker wrongly lets it through,
	// it blocks on the gate, and the test must fail instead of hanging.
	second := make(chan error, 1)
	go func() { second <- charge(b) }()
	select {
	case err := <-second:
		if !errors.Is(err, ErrBreakerOpen) {
			t.Errorf("second call during trial: want ErrBreakerOpen, got %v", err)
		}
	case <-time.After(time.Second):
		t.Error("second call during trial reached the provider")
	}
	close(p.gate)
	if err := <-trialDone; err != nil {
		t.Fatalf("trial: %v", err)
	}
}

// Cancelling on shutdown is not a provider failure.
func TestBreaker_CancelDoesNotCount(t *testing.T) {
	p := &scriptProvider{results: []error{context.Canceled, context.Canceled, context.Canceled, context.Canceled}}
	b, _ := newTestBreaker(p)
	for range 4 {
		_ = charge(b)
	}
	if err := charge(b); errors.Is(err, ErrBreakerOpen) {
		t.Fatal("breaker opened on cancellations")
	}
}

func TestBreaker_OpenReportsTheOpenTimeOnly(t *testing.T) {
	p := &scriptProvider{results: []error{errDown, errDown, errDown, nil}}
	b, clock := newTestBreaker(p)
	if b.Open() {
		t.Fatal("a new breaker reports open")
	}
	for range 3 {
		_ = charge(b)
	}
	if !b.Open() {
		t.Fatal("breaker not open after the threshold")
	}
	if g := testutil.ToFloat64(metrics.BreakerState); g != 1 {
		t.Fatalf("circuit_breaker_state %v while open, want 1", g)
	}
	// After the open time the worker must take a task again: it is the trial call.
	clock.advance(time.Minute)
	if b.Open() {
		t.Fatal("still open after the open time: the worker would never send the trial call")
	}
	if err := charge(b); err != nil {
		t.Fatalf("trial call: %v", err)
	}
	if b.Open() {
		t.Fatal("open after a successful trial")
	}
	if g := testutil.ToFloat64(metrics.BreakerState); g != 0 {
		t.Fatalf("circuit_breaker_state %v after closing, want 0", g)
	}
}
