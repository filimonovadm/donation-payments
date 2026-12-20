package queue

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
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
	// RetryDelay is how long JetStream waits before delivering a failed
	// task again. Fixed for now; backoff comes with the retry logic.
	RetryDelay time.Duration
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
	return &Consumer{nc: nc, cons: cons, log: log, RetryDelay: 5 * time.Second}, nil
}

func (c *Consumer) Close() { c.nc.Close() }

// Run fetches tasks and passes each one to handle until ctx is done.
//
//   - handle returns nil: Ack, the task is done and leaves the stream.
//   - handle returns an error: Nak with RetryDelay, JetStream delivers it again later.
//   - the message is not a valid Task: Term. It can never succeed, so
//     redelivering it would only block the queue.
func (c *Consumer) Run(ctx context.Context, handle func(context.Context, Task) error) {
	for ctx.Err() == nil {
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
	var t Task
	if err := json.Unmarshal(msg.Data(), &t); err != nil || t.DonationID == "" || t.IdempotencyKey == "" {
		c.log.Error("bad task, dropping", "data", string(msg.Data()), "err", err)
		_ = msg.Term() // if this fails, the message comes back and is dropped again
		return
	}
	if err := handle(ctx, t); err != nil {
		c.log.Warn("task failed, will retry", "idempotency_key", t.IdempotencyKey, "err", err)
		_ = msg.NakWithDelay(c.RetryDelay) // if this fails, ackWait redelivers it anyway
		return
	}
	// A lost ack means the task is delivered again. That is safe only
	// because the provider is called with the same idempotency key.
	if err := msg.Ack(); err != nil {
		c.log.Warn("ack failed", "idempotency_key", t.IdempotencyKey, "err", err)
	}
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}
