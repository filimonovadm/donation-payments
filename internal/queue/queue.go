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

// Stream: tests use their own, so they do not race with a running worker.
type Stream struct {
	Name    string
	Subject string
}

var Donations = Stream{Name: "DONATIONS", Subject: "donations.created"}

const (
	// A duplicate later than this gets through: the worker must be idempotent too.
	dedupWindow = 2 * time.Minute
)

type Task struct {
	DonationID     string `json:"donation_id"`
	IdempotencyKey string `json:"idempotency_key"`
}

// connect creates the stream if missing, so the API or the worker may start
// first. MaxReconnects(-1): the default gives up after ~2 minutes for good.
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

// Publish waits until the task is stored; the message ID is the idempotency
// key, so a task published twice is stored once.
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
