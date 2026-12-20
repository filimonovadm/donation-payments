// payment-worker reads donation tasks from JetStream, charges them through
// the payment provider and stores the result status.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/filimonovadm/donation-payments/internal/donation"
	"github.com/filimonovadm/donation-payments/internal/payment"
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
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		return errors.New("DATABASE_URL is required")
	}
	natsURL := os.Getenv("NATS_URL")
	if natsURL == "" {
		return errors.New("NATS_URL is required")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	store, err := donation.NewPostgres(ctx, dsn)
	if err != nil {
		return fmt.Errorf("postgres: %w", err)
	}
	defer store.Close()

	c, err := queue.NewConsumer(ctx, natsURL, queue.Donations, log)
	if err != nil {
		return fmt.Errorf("nats: %w", err)
	}
	defer c.Close()

	log.Info("worker started")
	// Run returns after SIGTERM, once the current batch is done.
	// Tasks it did not get to are handed back to JetStream.
	p := &payment.Processor{
		Store:         store,
		Provider:      stubProvider{log: log},
		Log:           log,
		ChargeTimeout: 10 * time.Second,
	}
	c.Run(ctx, p.Handle)
	log.Info("worker stopped")
	return nil
}

// stubProvider stands in for the payment provider until the mock provider
// service exists. It only logs the charge and always succeeds.
type stubProvider struct {
	log *slog.Logger
}

func (p stubProvider) Charge(_ context.Context, key string, d donation.Donation) error {
	p.log.Info("charged (stub)", "donation_id", d.ID, "idempotency_key", key, "amount_minor", d.AmountMinor)
	return nil
}
