package queue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

func testConsumer(t *testing.T) *Consumer {
	t.Helper()
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	c, err := NewConsumer(context.Background(), testURL(t), testStream, log)
	if err != nil {
		t.Fatal(err)
	}
	c.RetryDelay = 100 * time.Millisecond
	t.Cleanup(c.Close)
	return c
}

func testTask(t *testing.T) Task {
	return Task{
		DonationID:     "00000000-0000-4000-8000-000000000002",
		IdempotencyKey: fmt.Sprintf("%s-%d-%d", t.Name(), os.Getpid(), time.Now().UnixNano()),
	}
}

// runUntil runs the consumer until handle has been called for our task
// `calls` times, or fails after a timeout. Tasks left by other tests are acked.
func runUntil(t *testing.T, c *Consumer, task Task, calls int, handle func(attempt int) error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	attempt := 0
	c.Run(ctx, func(_ context.Context, got Task) error {
		if got.IdempotencyKey != task.IdempotencyKey {
			return nil
		}
		attempt++
		err := handle(attempt)
		if attempt == calls {
			cancel()
		}
		return err
	})
	if attempt != calls {
		t.Fatalf("want %d calls for our task, got %d", calls, attempt)
	}
}

// A handled task is acked. With WorkQueuePolicy JetStream then deletes it
// from the stream, so we check that the message is gone.
func TestConsumer_AckedTaskLeavesStream(t *testing.T) {
	p, c := testPublisher(t), testConsumer(t)
	ctx := context.Background()
	task := testTask(t)
	// Publish through js directly to learn the message's sequence number.
	data, err := json.Marshal(task)
	if err != nil {
		t.Fatal(err)
	}
	ack, err := p.js.Publish(ctx, testStream.Subject, data, jetstream.WithMsgID(task.IdempotencyKey))
	if err != nil {
		t.Fatal(err)
	}
	runUntil(t, c, task, 1, func(int) error { return nil })

	stream, err := p.js.Stream(ctx, testStream.Name)
	if err != nil {
		t.Fatal(err)
	}
	// Ack is asynchronous, so give the server a moment.
	for range 20 {
		if _, err := stream.GetMsg(ctx, ack.Sequence); errors.Is(err, jetstream.ErrMsgNotFound) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("task is still in the stream: it was not acked")
}

// A failed task is not lost: JetStream delivers it again.
func TestConsumer_FailedTaskIsRedelivered(t *testing.T) {
	p, c := testPublisher(t), testConsumer(t)
	task := testTask(t)
	if err := p.Publish(context.Background(), task); err != nil {
		t.Fatal(err)
	}
	providerDown := errors.New("provider is down")
	runUntil(t, c, task, 2, func(attempt int) error {
		if attempt == 1 {
			return providerDown
		}
		return nil
	})
}
