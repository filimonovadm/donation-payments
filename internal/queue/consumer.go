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
	// consumerName is a durable consumer: JetStream remembers which tasks
	// it has acked, so a restarted worker continues where it stopped.
	consumerName = "payment-worker"

	// If the worker takes a task and does not ack it within ackWait
	// (crashed, hung), JetStream delivers the task again.
	ackWait = 30 * time.Second

	fetchBatch   = 10
	fetchMaxWait = 2 * time.Second
)

type Consumer struct {
	nc   *nats.Conn
	cons jetstream.Consumer
	log  *slog.Logger

	// Retry policy for a task whose handler failed: the delay grows from
	// RetryBase, doubling each attempt, up to RetryMax. After MaxAttempts
	// deliveries the task is dropped (Term) and logged as an error; the
	// donation stays pending until reconciliation finds it.
	RetryBase   time.Duration
	RetryMax    time.Duration
	MaxAttempts int

	// Paused, if set, is asked before taking tasks. While it is true the
	// consumer takes nothing: tasks wait in the stream and spend no
	// attempts (backpressure). The worker passes its circuit breaker here.
	Paused func() bool
	// PausedRetry is the delay for a task already taken when the pause
	// began: it goes back with this short fixed delay, not the backoff.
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
		// 1s, 2s, 4s ... 5m: 15 attempts cover about 40 minutes of outage.
		RetryBase:   time.Second,
		RetryMax:    5 * time.Minute,
		MaxAttempts: 15,
		PausedRetry: 5 * time.Second,
	}, nil
}

func (c *Consumer) Close() { c.nc.Close() }

// Run fetches tasks and passes each one to handle until ctx is done.
//
//   - handle returns nil: Ack, the task is done and leaves the stream.
//   - handle returns an error: Nak with a growing delay, JetStream delivers
//     it again later; after MaxAttempts, Term (give up).
//   - the message is not a valid Task: Term. It can never succeed, so
//     redelivering it would only block the queue.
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
		// Shutting down: give the task back at once instead of waiting for ackWait.
		_ = msg.Nak() // if this fails, ackWait redelivers it anyway
		return
	}
	if c.paused() {
		// The pause began in the middle of this batch: hand the task back
		// untried, with a short fixed delay instead of a growing backoff.
		_ = msg.NakWithDelay(c.PausedRetry)
		return
	}
	var t Task
	if err := json.Unmarshal(msg.Data(), &t); err != nil || t.DonationID == "" || t.IdempotencyKey == "" {
		c.log.Error("bad task, dropping", "data", string(msg.Data()), "err", err)
		_ = msg.Term() // if this fails, the message comes back and is dropped again
		return
	}
	if err := handle(ctx, t); err != nil {
		c.retryOrGiveUp(ctx, msg, t, err)
		return
	}
	// A lost ack means the task is delivered again. That is safe only
	// because the provider is called with the same idempotency key.
	if err := msg.Ack(); err != nil {
		c.log.Warn("ack failed", "idempotency_key", t.IdempotencyKey, "err", err)
	}
}

// reportDepth sets queue_pending_tasks from the consumer's state on the
// server. If the server cannot be asked, the gauge keeps its last value.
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
		// Shutting down: the failure is ours, not the task's. Give it back now.
		_ = msg.Nak()
		return
	}
	// NumDelivered counts deliveries of this message, including redeliveries
	// after a worker crash, so the limit holds across restarts.
	attempt := 1
	if md, mdErr := msg.Metadata(); mdErr == nil {
		attempt = int(md.NumDelivered)
	}
	log := c.log.With("idempotency_key", t.IdempotencyKey, "attempt", attempt, "err", err)
	if attempt >= c.MaxAttempts {
		log.Error("task failed too many times, giving up")
		metrics.TaskGiveUps.Inc()
		_ = msg.Term() // if this fails, the task comes back and we give up again
		return
	}
	delay := retryDelay(attempt, c.RetryBase, c.RetryMax)
	log.Warn("task failed, will retry", "retry_in", delay)
	metrics.TaskRetries.Inc()
	_ = msg.NakWithDelay(delay) // if this fails, ackWait redelivers it anyway
}

// retryDelay is exponential backoff with jitter. Without jitter the delay
// for attempt n is base·2^(n-1), capped at max. The jitter picks a random
// value between half of that and all of it, so after an outage the failed
// tasks do not all come back at the same moment (thundering herd).
func retryDelay(attempt int, base, max time.Duration) time.Duration {
	d := max
	if attempt <= 30 { // beyond that the shift overflows; max applies anyway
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
