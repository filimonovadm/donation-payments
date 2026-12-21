// Package payment turns a queued task into a provider charge and a final
// donation status.
package payment

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/filimonovadm/donation-payments/internal/donation"
	"github.com/filimonovadm/donation-payments/internal/metrics"
	"github.com/filimonovadm/donation-payments/internal/queue"
)

var (
	ErrDeclined = errors.New("payment declined")
	// ErrTimeout: the charge may have happened.
	ErrTimeout  = errors.New("provider timeout")
	ErrNoCharge = errors.New("no such charge")
)

// Provider.Charge: nil, ErrDeclined, ErrTimeout, or another error for a
// failure where nothing was charged.
type Provider interface {
	Charge(ctx context.Context, idempotencyKey string, d donation.Donation) error
}

type Store interface {
	Get(ctx context.Context, id string) (donation.Donation, error)
	SetStatus(ctx context.Context, id string, to donation.Status) (bool, error)
}

type Processor struct {
	Store    Store
	Provider Provider
	Log      *slog.Logger
	// Running out of ChargeTimeout means unknown.
	ChargeTimeout time.Duration
}

// Handle: nil acks the task, an error retries it.
func (p *Processor) Handle(ctx context.Context, t queue.Task) error {
	log := p.Log.With("donation_id", t.DonationID, "idempotency_key", t.IdempotencyKey)

	d, err := p.Store.Get(ctx, t.DonationID)
	if errors.Is(err, donation.ErrNotFound) {
		log.Error("task for a missing donation, dropping")
		return nil
	}
	if err != nil {
		return fmt.Errorf("get donation: %w", err) // database down: retry later
	}
	if d.Status != donation.StatusPending {
		// A redelivered task; never charge an unknown donation blindly.
		log.Info("already processed, skipping", "status", d.Status)
		return nil
	}

	to, err := p.charge(ctx, t.IdempotencyKey, d)
	if err != nil {
		return err // the consumer logs it, with the attempt number
	}
	changed, err := p.Store.SetStatus(ctx, d.ID, to)
	if err != nil {
		// Retry: the same key gets the same answer without a second charge.
		return fmt.Errorf("set status %s: %w", to, err)
	}
	if changed {
		metrics.StatusChanges.WithLabelValues(string(to), "worker").Inc()
	}
	log.Info("donation processed", "status", to)
	return nil
}

// charge maps the provider's answer to a status; an error means retry.
func (p *Processor) charge(ctx context.Context, key string, d donation.Donation) (donation.Status, error) {
	callCtx, cancel := context.WithTimeout(ctx, p.ChargeTimeout)
	defer cancel()
	start := time.Now()
	err := p.Provider.Charge(callCtx, key, d)
	if !errors.Is(err, ErrBreakerOpen) { // not sent: no latency to measure
		metrics.ProviderDuration.Observe(time.Since(start).Seconds())
	}

	ourTimeout := errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil
	switch {
	case err == nil:
		metrics.ProviderCalls.WithLabelValues("succeeded").Inc()
		return donation.StatusSucceeded, nil
	case errors.Is(err, ErrDeclined):
		metrics.ProviderCalls.WithLabelValues("declined").Inc()
		return donation.StatusFailed, nil
	case errors.Is(err, ErrTimeout), ourTimeout:
		metrics.ProviderCalls.WithLabelValues("timeout").Inc()
		return donation.StatusUnknown, nil
	case errors.Is(err, ErrBreakerOpen):
		metrics.ProviderCalls.WithLabelValues("breaker_open").Inc()
		return "", fmt.Errorf("charge: %w", err)
	default:
		metrics.ProviderCalls.WithLabelValues("error").Inc()
		return "", fmt.Errorf("charge: %w", err)
	}
}
