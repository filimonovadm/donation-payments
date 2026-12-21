package queue

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/filimonovadm/donation-payments/internal/metrics"
)

const (
	consumerName = "payment-worker"

	ackWait = 30 * time.Second

	fetchBatch   = 10
	fetchMaxWait = 2 * time.Second
)

type Consumer struct {
	nc   *nats.Conn
	cons jetstream.Consumer
	log  *slog.Logger

	// Backoff from RetryBase to RetryMax; after MaxAttempts the task is
	// dropped and reconciliation picks the donation up.
	RetryBase   time.Duration
	RetryMax    time.Duration
	MaxAttempts int

	// While Paused returns true no tasks are taken, so none spend attempts.
	// A task taken just before the pause goes back after PausedRetry.
	Paused      func() bool
	PausedRetry time.Duration
}

func NewConsumer(ctx context.Context, url string, s Stream, log *slog.Logger) (*Consumer, error) {
	nc, js, err := connect(ctx, url, s)
	if err != nil {
		return nil, err
	}
	cons, err := js.CreateOrUpdateConsumer(ctx, s.Name, jetstream.ConsumerConfig{
		Durable:   consumerName,
		AckPolicy: jetstream.AckExplicitPolicy,
		AckWait:   ackWait,
	})
	if err != nil {
		nc.Close()
		return nil, fmt.Errorf("create consumer: %w", err)
	}
	return &Consumer{
		nc:   nc,
		cons: cons,
		log:  log,
		// 15 attempts from 1s to 5m cover about 40 minutes.
		RetryBase:   time.Second,
		RetryMax:    5 * time.Minute,
		MaxAttempts: 15,
		PausedRetry: 5 * time.Second,
	}, nil
}

func (c *Consumer) Close() { c.nc.Close() }

// Run passes tasks to handle until ctx is done: nil → Ack, error → Nak with
// backoff, a malformed task → Term.
func (c *Consumer) Run(ctx context.Context, handle func(context.Context, Task) error) {
	wasPaused := false
	for ctx.Err() == nil {
		c.reportDepth(ctx)
		if c.paused() {
			if !wasPaused {
				c.log.Warn("paused: not taking tasks")
				wasPaused = true
			}
			sleep(ctx, time.Second)
			continue
		}
		if wasPaused {
			c.log.Info("resumed taking tasks")
			wasPaused = false
		}
		batch, err := c.cons.Fetch(fetchBatch, jetstream.FetchMaxWait(fetchMaxWait))
		if err != nil {
			// NATS is unreachable: wait a little and try again.
			c.log.Warn("fetch failed", "err", err)
			sleep(ctx, time.Second)
			continue
		}
		for msg := range batch.Messages() {
			c.process(ctx, msg, handle)
		}
		if err := batch.Error(); err != nil {
			c.log.Warn("fetch batch failed", "err", err)
		}
	}
}

func (c *Consumer) process(ctx context.Context, msg jetstream.Msg, handle func(context.Context, Task) error) {
	if ctx.Err() != nil {
		_ = msg.Nak() // shutting down: give it back now
		return
	}
	if c.paused() {
		_ = msg.NakWithDelay(c.PausedRetry)
		return
	}
	var t Task
	if err := json.Unmarshal(msg.Data(), &t); err != nil || t.DonationID == "" || t.IdempotencyKey == "" {
		c.log.Error("bad task, dropping", "data", string(msg.Data()), "err", err)
		_ = msg.Term()
		return
	}
	if err := handle(ctx, t); err != nil {
		c.retryOrGiveUp(ctx, msg, t, err)
		return
	}
	// A lost ack redelivers the task; the idempotency key makes that safe.
	if err := msg.Ack(); err != nil {
		c.log.Warn("ack failed", "idempotency_key", t.IdempotencyKey, "err", err)
	}
}

// reportDepth counts undelivered plus unacked tasks.
func (c *Consumer) reportDepth(ctx context.Context) {
	info, err := c.cons.Info(ctx)
	if err != nil {
		return
	}
	metrics.QueuePending.Set(float64(info.NumPending + uint64(info.NumAckPending)))
}

func (c *Consumer) paused() bool {
	return c.Paused != nil && c.Paused()
}

func (c *Consumer) retryOrGiveUp(ctx context.Context, msg jetstream.Msg, t Task, err error) {
	if ctx.Err() != nil {
		_ = msg.Nak() // our shutdown, not the task's fault
		return
	}
	// NumDelivered is kept by the server, so the limit survives restarts.
	attempt := 1
	if md, mdErr := msg.Metadata(); mdErr == nil {
		attempt = int(md.NumDelivered)
	}
	log := c.log.With("idempotency_key", t.IdempotencyKey, "attempt", attempt, "err", err)
	if attempt >= c.MaxAttempts {
		log.Error("task failed too many times, giving up")
		metrics.TaskGiveUps.Inc()
		_ = msg.Term()
		return
	}
	delay := retryDelay(attempt, c.RetryBase, c.RetryMax)
	log.Warn("task failed, will retry", "retry_in", delay)
	metrics.TaskRetries.Inc()
	_ = msg.NakWithDelay(delay)
}

// retryDelay: base·2^(n-1) capped at max, with jitter in [d/2, d] so failed
// tasks do not all return at once.
func retryDelay(attempt int, base, max time.Duration) time.Duration {
	d := max
	if attempt <= 30 { // avoid shift overflow
		if exp := base << (attempt - 1); exp > 0 && exp < max {
			d = exp
		}
	}
	half := d / 2
	return half + rand.N(d-half+1)
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}
