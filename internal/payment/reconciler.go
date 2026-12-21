package payment

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/filimonovadm/donation-payments/internal/donation"
	"github.com/filimonovadm/donation-payments/internal/metrics"
)

type ReconcileStore interface {
	ListStuck(ctx context.Context, unknownAfter, pendingAfter time.Duration, limit int) ([]donation.Stuck, error)
	SetStatus(ctx context.Context, id string, to donation.Status) (bool, error)
	Requeue(ctx context.Context, donationID string, after time.Duration) (bool, error)
}

// Lookuper: nil, ErrDeclined, ErrNoCharge, or another error for a failure.
type Lookuper interface {
	Lookup(ctx context.Context, idempotencyKey string) error
}

// Reconciler asks the provider, the source of truth:
//
//	charged/declined   -> succeeded/failed
//	unknown, no charge -> failed
//	pending, no charge -> task requeued
type Reconciler struct {
	Store    ReconcileStore
	Provider Lookuper
	Log      *slog.Logger
	// UnknownAfter: a charge still in progress must not read as "none".
	UnknownAfter time.Duration
	// PendingAfter must exceed all retries of a task (~40 min).
	PendingAfter  time.Duration
	LookupTimeout time.Duration
	Batch         int
}

// RunOnce stops at the first error: the provider is likely down.
func (r *Reconciler) RunOnce(ctx context.Context) error {
	items, err := r.Store.ListStuck(ctx, r.UnknownAfter, r.PendingAfter, r.Batch)
	if err != nil {
		return err
	}
	for _, it := range items {
		if err := r.reconcile(ctx, it); err != nil {
			return fmt.Errorf("donation %s: %w", it.ID, err)
		}
	}
	return nil
}

func (r *Reconciler) reconcile(ctx context.Context, it donation.Stuck) error {
	lctx, cancel := context.WithTimeout(ctx, r.LookupTimeout)
	err := r.Provider.Lookup(lctx, it.IdempotencyKey)
	cancel()

	log := r.Log.With("donation_id", it.ID, "was", it.Status)
	switch {
	case err == nil:
		return r.set(ctx, log, it.ID, donation.StatusSucceeded)
	case errors.Is(err, ErrDeclined):
		return r.set(ctx, log, it.ID, donation.StatusFailed)
	case errors.Is(err, ErrNoCharge) && it.Status == donation.StatusUnknown:
		return r.set(ctx, log, it.ID, donation.StatusFailed)
	case errors.Is(err, ErrNoCharge):
		requeued, err := r.Store.Requeue(ctx, it.ID, r.PendingAfter)
		if err != nil {
			return err
		}
		if requeued {
			log.Info("reconciled: no charge at the provider, task requeued")
			metrics.ReconcileRequeues.Inc()
		}
		return nil
	default:
		return fmt.Errorf("lookup: %w", err)
	}
}

func (r *Reconciler) set(ctx context.Context, log *slog.Logger, id string, to donation.Status) error {
	changed, err := r.Store.SetStatus(ctx, id, to)
	if err != nil {
		return err
	}
	if changed {
		log.Info("reconciled", "status", to)
		metrics.StatusChanges.WithLabelValues(string(to), "reconciler").Inc()
	}
	return nil
}
