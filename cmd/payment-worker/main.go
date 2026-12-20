// payment-worker reads donation tasks from JetStream and charges them
// through the payment provider.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/filimonovadm/donation-payments/internal/queue"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(log); err != nil {
		log.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	natsURL := os.Getenv("NATS_URL")
	if natsURL == "" {
		return errors.New("NATS_URL is required")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	c, err := queue.NewConsumer(ctx, natsURL, queue.Donations, log)
	if err != nil {
		return fmt.Errorf("nats: %w", err)
	}
	defer c.Close()

	log.Info("worker started")
	// Run returns after SIGTERM, once the current batch is done.
	// Tasks it did not get to are handed back to JetStream.
	c.Run(ctx, chargeStub(log))
	log.Info("worker stopped")
	return nil
}

// chargeStub stands in for the payment provider until the mock provider
// service exists. It only logs the charge. The real call will pass the
// idempotency key to the provider, so a task delivered twice is charged once.
func chargeStub(log *slog.Logger) func(context.Context, queue.Task) error {
	return func(_ context.Context, t queue.Task) error {
		log.Info("charged (stub)", "donation_id", t.DonationID, "idempotency_key", t.IdempotencyKey)
		return nil
	}
}
