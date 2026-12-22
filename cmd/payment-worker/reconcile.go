package main

import (
	"context"
	"log/slog"
	"time"
)

// runEvery runs a pass at start and every interval until ctx is done.
func runEvery(ctx context.Context, log *slog.Logger, name string, interval time.Duration, pass func(context.Context) error) {
	for {
		if err := pass(ctx); err != nil && ctx.Err() == nil {
			log.Warn(name+" pass failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}
