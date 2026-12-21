package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/filimonovadm/donation-payments/internal/payment"
)

// runReconciler runs a pass at start and every interval.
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
