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

// ErrBreakerOpen: nothing was sent, so a retry is safe.
var ErrBreakerOpen = errors.New("circuit breaker is open")

type breakerState string

const (
	stateClosed   breakerState = "closed"    // calls go through
	stateOpen     breakerState = "open"      // calls are refused at once
	stateHalfOpen breakerState = "half-open" // one trial call is allowed
)

// Breaker opens after Threshold failures in a row, refuses calls for
// OpenFor, then lets one trial call decide. It keeps donations pending
// instead of unknown while the provider hangs.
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

// Open pauses the worker. It turns false when OpenFor is over, so the next
// call can be the trial.
func (b *Breaker) Open() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state == stateOpen && b.now().Sub(b.openedAt) < b.openFor
}

// setState is called with b.mu held.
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
		// Our shutdown says nothing about the provider.
		if b.state == stateHalfOpen {
			b.setState(stateOpen)
		}
	case err == nil, errors.Is(err, ErrDeclined):
		// A decline means the provider works.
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
