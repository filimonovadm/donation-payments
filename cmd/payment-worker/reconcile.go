package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/filimonovadm/donation-payments/internal/payment"
)

// runReconciler runs a reconciliation pass at start and then every
// interval, until ctx is done. A failed pass is logged and retried at the
// next tick; nothing is lost, the donations stay stuck until then.
func runReconciler(ctx context.Context, log *slog.Logger, r *payment.Reconciler, interval time.Duration) {
	for {
		if err := r.RunOnce(ctx); err != nil && ctx.Err() == nil {
			log.Warn("reconciliation pass failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}
