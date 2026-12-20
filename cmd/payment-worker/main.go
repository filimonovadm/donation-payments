// payment-worker reads donation tasks from JetStream, charges them through
// the payment provider and stores the result status.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/filimonovadm/donation-payments/internal/donation"
	"github.com/filimonovadm/donation-payments/internal/metrics"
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
	chargeTimeout, err := duration("CHARGE_TIMEOUT", "10s")
	if err != nil {
		return err
	}
	// Reconciliation: how often, and when a donation counts as stuck.
	metricsAddr := getenv("METRICS_ADDR", ":9100")
	reconcileEvery, err := duration("RECONCILE_INTERVAL", "1m")
	if err != nil {
		return err
	}
	unknownAfter, err := duration("UNKNOWN_AFTER", "5m")
	if err != nil {
		return err
	}
	// Longer than all retries of a task (~40 min).
	pendingAfter, err := duration("PENDING_AFTER", "1h")
	if err != nil {
		return err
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

	client := provider.New(providerURL)
	rec := &payment.Reconciler{
		Store:         store,
		Provider:      client,
		Log:           log,
		UnknownAfter:  unknownAfter,
		PendingAfter:  pendingAfter,
		LookupTimeout: chargeTimeout,
		Batch:         100,
	}
	recDone := make(chan struct{})
	go func() {
		defer close(recDone)
		runReconciler(ctx, log, rec, reconcileEvery)
	}()
	// Deferred after store.Close, so it runs before it: the database is
	// closed only once the reconciler has stopped.
	defer func() { <-recDone }()

	// The worker has no API, so metrics get their own small HTTP server.
	ms := &http.Server{Addr: metricsAddr, Handler: metrics.Handler(), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := ms.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			log.Error("metrics server", "err", err)
		}
	}()
	defer ms.Close()

	log.Info("worker started", "metrics_addr", metricsAddr)
	// Run returns after SIGTERM, once the current batch is done.
	// Tasks it did not get to are handed back to JetStream.
	// 5 failures in a row open the breaker for 30 s. While it is open the
	// consumer takes no tasks, so they wait in the stream without spending
	// retry attempts.
	breaker := payment.NewBreaker(client, 5, 30*time.Second, log)
	c.Paused = breaker.Open
	p := &payment.Processor{
		Store:         store,
		Provider:      breaker,
		Log:           log,
		ChargeTimeout: chargeTimeout,
	}
	c.Run(ctx, p.Handle)
	log.Info("worker stopped")
	return nil
}

func duration(key, def string) (time.Duration, error) {
	d, err := time.ParseDuration(getenv(key, def))
	if err != nil {
		return 0, fmt.Errorf("%s: %w", key, err)
	}
	return d, nil
}

func getenv(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
