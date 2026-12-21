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

// Stream names a JetStream stream and the subject it stores.
// Tests use their own stream, so they do not race with a running worker.
type Stream struct {
	Name    string
	Subject string
}

// Donations is the stream the API and the payment worker use.
var Donations = Stream{Name: "DONATIONS", Subject: "donations.created"}

const (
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

// connect connects to NATS and creates the stream if it does not exist.
// Both the API and the worker call it, so either one can start first.
//
// WorkQueuePolicy: a message is deleted from the stream once a worker
// acks it, so the stream holds only tasks that are not processed yet.
//
// MaxReconnects(-1): keep reconnecting for as long as NATS is down. The
// default gives up after 60 tries (about 2 minutes) and closes the
// connection for good: the relay would then never publish again, and
// donations would wait in the outbox until the API is restarted.
func connect(ctx context.Context, url string, s Stream) (*nats.Conn, jetstream.JetStream, error) {
	nc, err := nats.Connect(url, nats.MaxReconnects(-1))
	if err != nil {
		return nil, nil, fmt.Errorf("connect: %w", err)
	}
	js, err := jetstream.New(nc)
	if err != nil {
		nc.Close()
		return nil, nil, fmt.Errorf("jetstream: %w", err)
	}
	_, err = js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
		Name:       s.Name,
		Subjects:   []string{s.Subject},
		Storage:    jetstream.FileStorage,
		Retention:  jetstream.WorkQueuePolicy,
		Duplicates: dedupWindow,
	})
	if err != nil {
		nc.Close()
		return nil, nil, fmt.Errorf("create stream: %w", err)
	}
	return nc, js, nil
}

type Publisher struct {
	nc     *nats.Conn
	js     jetstream.JetStream
	stream Stream
}

func NewPublisher(ctx context.Context, url string, s Stream) (*Publisher, error) {
	nc, js, err := connect(ctx, url, s)
	if err != nil {
		return nil, err
	}
	return &Publisher{nc: nc, js: js, stream: s}, nil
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
	if _, err := p.js.Publish(ctx, p.stream.Subject, data, jetstream.WithMsgID(t.IdempotencyKey)); err != nil {
		return fmt.Errorf("publish: %w", err)
	}
	return nil
}
