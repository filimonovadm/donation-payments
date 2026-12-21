package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/filimonovadm/donation-payments/internal/donation"
	"github.com/filimonovadm/donation-payments/internal/metrics"
	"github.com/filimonovadm/donation-payments/internal/queue"
)

const (
	relayBatch    = 100
	relayInterval = 500 * time.Millisecond
	// A pass holds row locks: it must not hang on NATS.
	relayPassTimeout = 10 * time.Second
)

// runRelay publishes the outbox; a full batch starts the next pass at once.
// While NATS is down rows wait in the outbox.
func runRelay(ctx context.Context, log *slog.Logger, store *donation.Postgres, pub *queue.Publisher) {
	publish := func(ctx context.Context, it donation.OutboxItem) error {
		return pub.Publish(ctx, queue.Task{DonationID: it.DonationID, IdempotencyKey: it.IdempotencyKey})
	}
	for {
		passCtx, cancel := context.WithTimeout(ctx, relayPassTimeout)
		n, err := store.PublishOutbox(passCtx, relayBatch, publish)
		if err != nil && ctx.Err() == nil {
			log.Warn("outbox relay pass failed", "published", n, "err", err)
		}
		cancel()
		// Own timeout: a hung pass must not hide the backlog.
		countCtx, cancelCount := context.WithTimeout(ctx, 2*time.Second)
		if backlog, err := store.OutboxBacklog(countCtx); err == nil {
			metrics.OutboxBacklog.Set(float64(backlog))
		}
		cancelCount()
		if n == relayBatch {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(relayInterval):
		}
	}
}
