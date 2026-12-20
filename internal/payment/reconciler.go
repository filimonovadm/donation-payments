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

// ReconcileStore is the part of the donation store the reconciler needs.
type ReconcileStore interface {
	ListStuck(ctx context.Context, unknownAfter, pendingAfter time.Duration, limit int) ([]donation.Stuck, error)
	SetStatus(ctx context.Context, id string, to donation.Status) (bool, error)
	Requeue(ctx context.Context, donationID string, after time.Duration) (bool, error)
}

// Lookuper asks the provider what happened to the charge made under a key.
// It returns nil for succeeded, ErrDeclined, ErrNoCharge, or any other
// error for a temporary failure (see provider.Client.Lookup).
type Lookuper interface {
	Lookup(ctx context.Context, idempotencyKey string) error
}

// Reconciler settles donations the normal path left open, using the
// provider as the source of truth:
//
//	unknown + charged/declined -> succeeded/failed
//	unknown + no charge        -> failed (the call never reached the provider)
//	pending + charged/declined -> succeeded/failed
//	pending + no charge        -> task requeued (lost, or gave up retrying)
type Reconciler struct {
	Store    ReconcileStore
	Provider Lookuper
	Log      *slog.Logger
	// UnknownAfter is the grace period before an unknown donation is
	// checked, so a charge still in progress is not read as "none".
	UnknownAfter time.Duration
	// PendingAfter must be longer than all retries of a task (~40 min):
	// a pending donation is only stuck once nobody is working on it.
	PendingAfter  time.Duration
	LookupTimeout time.Duration
	Batch         int
}

// RunOnce checks one batch of stuck donations. It stops at the first error:
// a failed lookup most likely means the provider is down, and the rest of
// the batch waits for the next pass instead of piling onto it.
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
		// Our call timed out before it reached the provider: no money taken.
		return r.set(ctx, log, it.ID, donation.StatusFailed)
	case errors.Is(err, ErrNoCharge):
		// Pending and never charged: the task was lost or gave up. Send it
		// again; the charge uses the same key, so it cannot happen twice.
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
