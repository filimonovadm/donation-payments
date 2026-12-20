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
	"github.com/filimonovadm/donation-payments/internal/queue"
)

var (
	// ErrDeclined: the provider refused the charge (card declined, fraud check).
	ErrDeclined = errors.New("payment declined")
	// ErrTimeout: the provider did not answer in time. The charge may have happened.
	ErrTimeout = errors.New("provider timeout")
	// ErrNoCharge: the provider has no charge under this key, so no money was taken.
	ErrNoCharge = errors.New("no such charge")
)

// Provider charges a donation. The idempotency key goes to the provider,
// so asking again with the same key never charges twice.
//
// Charge returns nil on success, ErrDeclined or ErrTimeout for those
// outcomes, and any other error for a temporary failure where the provider
// did not charge (5xx, connection refused).
type Provider interface {
	Charge(ctx context.Context, idempotencyKey string, d donation.Donation) error
}

// Store is the part of the donation store the processor needs.
type Store interface {
	Get(ctx context.Context, id string) (donation.Donation, error)
	SetStatus(ctx context.Context, id string, to donation.Status) (bool, error)
}

type Processor struct {
	Store    Store
	Provider Provider
	Log      *slog.Logger
	// ChargeTimeout limits one provider call. Running out of it means unknown.
	ChargeTimeout time.Duration
}

// Handle processes one task. A nil result means "done, ack the task";
// an error means "try again later" and the consumer naks the task.
func (p *Processor) Handle(ctx context.Context, t queue.Task) error {
	log := p.Log.With("donation_id", t.DonationID, "idempotency_key", t.IdempotencyKey)

	d, err := p.Store.Get(ctx, t.DonationID)
	if errors.Is(err, donation.ErrNotFound) {
		// Cannot happen while outbox rows reference donations; retrying will not help.
		log.Error("task for a missing donation, dropping")
		return nil
	}
	if err != nil {
		return fmt.Errorf("get donation: %w", err) // database down: retry later
	}
	if d.Status != donation.StatusPending {
		// The task came again (lost ack, or a relay duplicate after the dedup
		// window). succeeded/failed need nothing more; for unknown, charging
		// again blindly is exactly what we must not do.
		log.Info("already processed, skipping", "status", d.Status)
		return nil
	}

	to, err := p.charge(ctx, t.IdempotencyKey, d)
	if err != nil {
		return err // the consumer logs it, with the attempt number
	}
	if _, err := p.Store.SetStatus(ctx, d.ID, to); err != nil {
		// The provider has answered but the status is not saved. Retry: the
		// donation is still pending, so the provider is asked again with the
		// same key and returns the same result without charging twice.
		return fmt.Errorf("set status %s: %w", to, err)
	}
	log.Info("donation processed", "status", to)
	return nil
}

// charge calls the provider and maps its answer to a donation status.
// An error means a temporary failure: nothing was charged, retry later.
func (p *Processor) charge(ctx context.Context, key string, d donation.Donation) (donation.Status, error) {
	callCtx, cancel := context.WithTimeout(ctx, p.ChargeTimeout)
	defer cancel()
	err := p.Provider.Charge(callCtx, key, d)

	// Our own timeout ran out, but the worker is not shutting down.
	ourTimeout := errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil
	switch {
	case err == nil:
		return donation.StatusSucceeded, nil
	case errors.Is(err, ErrDeclined):
		return donation.StatusFailed, nil
	case errors.Is(err, ErrTimeout), ourTimeout:
		return donation.StatusUnknown, nil
	default:
		return "", fmt.Errorf("charge: %w", err)
	}
}
