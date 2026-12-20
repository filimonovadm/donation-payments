package payment

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/filimonovadm/donation-payments/internal/donation"
	"github.com/filimonovadm/donation-payments/internal/metrics"
)

// ErrBreakerOpen: the call was not sent, because the provider has been
// failing. Nothing was charged, so the task is safe to retry later.
var ErrBreakerOpen = errors.New("circuit breaker is open")

type breakerState string

const (
	stateClosed   breakerState = "closed"    // calls go through
	stateOpen     breakerState = "open"      // calls are refused at once
	stateHalfOpen breakerState = "half-open" // one trial call is allowed
)

// Breaker is a circuit breaker around a Provider. After Threshold failures
// in a row it opens and refuses calls for OpenFor; then it lets one trial
// call through. If the trial succeeds it closes, if not it opens again.
//
// Why: when the provider is down or hanging, every call only adds load to
// it and, on a timeout, makes one more donation unknown. Refusing early
// keeps donations pending until the provider is back.
type Breaker struct {
	next      Provider
	threshold int
	openFor   time.Duration
	log       *slog.Logger
	now       func() time.Time // tests replace it

	mu       sync.Mutex
	state    breakerState
	failures int // failures in a row
	openedAt time.Time
}

func NewBreaker(next Provider, threshold int, openFor time.Duration, log *slog.Logger) *Breaker {
	return &Breaker{
		next:      next,
		threshold: threshold,
		openFor:   openFor,
		log:       log,
		now:       time.Now,
		state:     stateClosed,
	}
}

func (b *Breaker) Charge(ctx context.Context, key string, d donation.Donation) error {
	if !b.allow() {
		return ErrBreakerOpen
	}
	err := b.next.Charge(ctx, key, d)
	b.record(err)
	return err
}

// Open reports whether the breaker refuses calls right now. The worker
// checks it to stop taking tasks while the provider is down, instead of
// taking them and failing each one (which costs a retry attempt each).
// Once the open time is over it reports false, so the next call can be
// the half-open trial.
func (b *Breaker) Open() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state == stateOpen && b.now().Sub(b.openedAt) < b.openFor
}

// setState changes the state and shows it in the circuit_breaker_state
// gauge (0 closed, 1 open, 2 half-open). Called with b.mu held.
func (b *Breaker) setState(s breakerState) {
	b.state = s
	switch s {
	case stateOpen:
		metrics.BreakerState.Set(1)
	case stateHalfOpen:
		metrics.BreakerState.Set(2)
	default:
		metrics.BreakerState.Set(0)
	}
}

func (b *Breaker) allow() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch b.state {
	case stateOpen:
		if b.now().Sub(b.openedAt) < b.openFor {
			return false
		}
		b.setState(stateHalfOpen)
		b.log.Info("circuit breaker half-open, sending a trial call")
		return true
	case stateHalfOpen:
		return false // the trial call is still running
	default:
		return true
	}
}

func (b *Breaker) record(err error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	switch {
	case errors.Is(err, context.Canceled):
		// Our own shutdown, says nothing about the provider. A cancelled
		// trial call puts the breaker back to open, so the next call is a
		// new trial.
		if b.state == stateHalfOpen {
			b.setState(stateOpen)
		}
	case err == nil, errors.Is(err, ErrDeclined):
		// A decline is a normal answer from a working provider.
		if b.state != stateClosed {
			b.log.Info("circuit breaker closed")
		}
		b.setState(stateClosed)
		b.failures = 0
	default:
		b.failures++
		if b.state == stateHalfOpen || b.failures >= b.threshold {
			if b.state != stateOpen {
				b.log.Warn("circuit breaker opened", "failures_in_a_row", b.failures, "open_for", b.openFor, "err", err)
			}
			b.setState(stateOpen)
			b.openedAt = b.now()
		}
	}
}
