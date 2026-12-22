// payment-worker charges queued donations and stores the result.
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
	chargeTimeout, err := duration("CHARGE_TIMEOUT", "10s")
	if err != nil {
		return err
	}
	metricsAddr := getenv("METRICS_ADDR", ":9100")
	reconcileEvery, err := duration("RECONCILE_INTERVAL", "1m")
	if err != nil {
		return err
	}
	auditEvery, err := duration("AUDIT_INTERVAL", "5m")
	if err != nil {
		return err
	}
	auditWindow, err := duration("AUDIT_WINDOW", "24h")
	if err != nil {
		return err
	}
	auditGrace, err := duration("AUDIT_GRACE", "30m")
	if err != nil {
		return err
	}
	unknownAfter, err := duration("UNKNOWN_AFTER", "5m")
	if err != nil {
		return err
	}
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
	audit := &payment.Auditor{Store: store, Provider: client, Window: auditWindow, Grace: auditGrace, Timeout: 30 * time.Second}
	recDone := make(chan struct{})
	go func() {
		defer close(recDone)
		runEvery(ctx, log, "reconciliation", reconcileEvery, rec.RunOnce)
	}()
	auditDone := make(chan struct{})
	go func() {
		defer close(auditDone)
		runEvery(ctx, log, "audit", auditEvery, func(ctx context.Context) error {
			m, err := audit.RunOnce(ctx)
			if err == nil && m != (payment.Mismatches{}) {
				log.Error("provider records disagree with ours", "charged_twice", m.ChargedTwice, "charged_not_shown_paid", m.ChargedNotShownPaid)
			}
			return err
		})
	}()
	// Runs before store.Close: both loops stop first.
	defer func() { <-recDone; <-auditDone }()

	ms := &http.Server{Addr: metricsAddr, Handler: metrics.Handler(), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := ms.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			log.Error("metrics server", "err", err)
		}
	}()
	defer ms.Close()

	log.Info("worker started", "metrics_addr", metricsAddr)
	breaker := payment.NewBreaker(client, 5, 30*time.Second, log)
	c.Paused = breaker.Open // no tasks taken while the provider is down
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
