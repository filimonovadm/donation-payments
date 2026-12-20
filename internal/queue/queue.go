// Package queue publishes donation tasks to NATS JetStream.
package queue

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

const (
	StreamName = "DONATIONS"
	Subject    = "donations.created"

	// JetStream remembers message IDs for this long and drops a message
	// whose ID it has already seen. A duplicate that comes later than this
	// gets through, so the worker must be idempotent too (it calls the
	// provider with the same idempotency key).
	dedupWindow = 2 * time.Minute
)

// Task is the message the payment worker reads from the queue.
type Task struct {
	DonationID     string `json:"donation_id"`
	IdempotencyKey string `json:"idempotency_key"`
}

type Publisher struct {
	nc *nats.Conn
	js jetstream.JetStream
}

// NewPublisher connects to NATS and creates the stream if it does not exist.
//
// WorkQueuePolicy: a message is deleted from the stream once a worker
// acks it, so the stream holds only tasks that are not processed yet.
func NewPublisher(ctx context.Context, url string) (*Publisher, error) {
	nc, err := nats.Connect(url)
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}
	js, err := jetstream.New(nc)
	if err != nil {
		nc.Close()
		return nil, fmt.Errorf("jetstream: %w", err)
	}
	_, err = js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
		Name:       StreamName,
		Subjects:   []string{Subject},
		Storage:    jetstream.FileStorage,
		Retention:  jetstream.WorkQueuePolicy,
		Duplicates: dedupWindow,
	})
	if err != nil {
		nc.Close()
		return nil, fmt.Errorf("create stream: %w", err)
	}
	return &Publisher{nc: nc, js: js}, nil
}

func (p *Publisher) Close() { p.nc.Close() }

// Publish sends the task and waits until JetStream has stored it.
// The message ID is the idempotency key: publishing the same task twice
// (for example, after the relay crashed before marking the outbox row)
// stores it only once.
func (p *Publisher) Publish(ctx context.Context, t Task) error {
	data, err := json.Marshal(t)
	if err != nil {
		return fmt.Errorf("marshal task: %w", err)
	}
	if _, err := p.js.Publish(ctx, Subject, data, jetstream.WithMsgID(t.IdempotencyKey)); err != nil {
		return fmt.Errorf("publish: %w", err)
	}
	return nil
}
