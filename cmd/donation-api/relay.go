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
	// A pass holds row locks while it publishes, so it must not hang
	// forever if NATS stops answering.
	relayPassTimeout = 10 * time.Second
)

// runRelay moves tasks from the outbox table to JetStream until ctx is done.
// If a pass fills the whole batch, more rows are probably waiting, so the
// next pass starts at once; otherwise it waits relayInterval.
//
// If NATS is down, passes fail and rows stay in the outbox. The API keeps
// accepting donations; the relay catches up when NATS is back.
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
		// Growing backlog = the queue is down or the relay is too slow.
		// Its own short timeout: when NATS hangs, the pass uses up passCtx,
		// and that is exactly when this number must still be reported.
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
