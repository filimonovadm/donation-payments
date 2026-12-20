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
	"github.com/filimonovadm/donation-payments/internal/provider"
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
	providerURL := os.Getenv("PROVIDER_URL")
	if providerURL == "" {
		return errors.New("PROVIDER_URL is required")
	}
	// Longer than this, and a charge is marked unknown.
	chargeTimeout, err := time.ParseDuration(getenv("CHARGE_TIMEOUT", "10s"))
	if err != nil {
		return fmt.Errorf("CHARGE_TIMEOUT: %w", err)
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
		Store: store,
		// 5 failures in a row open the breaker for 30 s.
		Provider:      payment.NewBreaker(provider.New(providerURL), 5, 30*time.Second, log),
		Log:           log,
		ChargeTimeout: chargeTimeout,
	}
	c.Run(ctx, p.Handle)
	log.Info("worker stopped")
	return nil
}

func getenv(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
