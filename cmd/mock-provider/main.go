// mock-provider runs the fake payment provider. Its faults are set with
// MOCK_* environment variables, so a chaos run is a matter of config.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/filimonovadm/donation-payments/internal/mockprovider"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(log); err != nil {
		log.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	addr := getenv("ADDR", ":8090")

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	srv := mockprovider.New(cfg, log)
	// MOCK_DATA_FILE keeps charges across restarts; empty means memory only.
	if path := os.Getenv("MOCK_DATA_FILE"); path != "" {
		if err := srv.UseFile(path); err != nil {
			return fmt.Errorf("data file: %w", err)
		}
		defer srv.Close()
		log.Info("charges kept in file", "path", path)
	}

	hs := &http.Server{
		Addr:              addr,
		Handler:           srv.Routes(),
		ReadHeaderTimeout: 5 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		// Without the secret: it must not end up in the logs.
		shown := cfg
		shown.WebhookSecret = nil
		log.Info("listening", "addr", addr, "config", fmt.Sprintf("%+v", shown))
		errCh <- hs.ListenAndServe()
	}()

	select {
	case err := <-errCh:
		if !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("listen: %w", err)
		}
		return nil
	case <-ctx.Done():
	}
	shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// Requests held by the timeout fault do not finish in time; that is fine for a mock.
	_ = hs.Shutdown(shutCtx)
	return nil
}

func loadConfig() (mockprovider.Config, error) {
	var cfg mockprovider.Config
	var err error
	if cfg.Latency, err = duration("MOCK_LATENCY", "0s"); err != nil {
		return cfg, err
	}
	if cfg.HangFor, err = duration("MOCK_HANG_FOR", "30s"); err != nil {
		return cfg, err
	}
	if cfg.ErrorRate, err = rate("MOCK_ERROR_RATE"); err != nil {
		return cfg, err
	}
	if cfg.DeclineRate, err = rate("MOCK_DECLINE_RATE"); err != nil {
		return cfg, err
	}
	if cfg.TimeoutRate, err = rate("MOCK_TIMEOUT_RATE"); err != nil {
		return cfg, err
	}
	if cfg.WebhookDupRate, err = rate("MOCK_WEBHOOK_DUP_RATE"); err != nil {
		return cfg, err
	}
	if cfg.WebhookDelay, err = duration("MOCK_WEBHOOK_DELAY", "0s"); err != nil {
		return cfg, err
	}
	cfg.WebhookURL = os.Getenv("MOCK_WEBHOOK_URL")
	cfg.WebhookSecret = []byte(os.Getenv("WEBHOOK_SECRET"))
	if cfg.WebhookURL != "" && len(cfg.WebhookSecret) == 0 {
		return cfg, errors.New("MOCK_WEBHOOK_URL is set, WEBHOOK_SECRET is required")
	}
	return cfg, nil
}

func duration(key, def string) (time.Duration, error) {
	d, err := time.ParseDuration(getenv(key, def))
	if err != nil {
		return 0, fmt.Errorf("%s: %w", key, err)
	}
	return d, nil
}

// rate reads a share between 0 and 1; empty means 0 (no faults).
func rate(key string) (float64, error) {
	v, err := strconv.ParseFloat(getenv(key, "0"), 64)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", key, err)
	}
	if v < 0 || v > 1 {
		return 0, fmt.Errorf("%s: %v is not between 0 and 1", key, v)
	}
	return v, nil
}

func getenv(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
