package queue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/filimonovadm/donation-payments/internal/metrics"
)

func testConsumer(t *testing.T) *Consumer {
	t.Helper()
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	c, err := NewConsumer(context.Background(), testURL(t), testStream, log)
	if err != nil {
		t.Fatal(err)
	}
	c.RetryBase = 50 * time.Millisecond
	c.RetryMax = 200 * time.Millisecond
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
// `calls` times (and fails if it is called more often), or fails after a
// timeout. Tasks left by other tests are acked.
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
		if attempt == calls {
			// Stop a little later, not right now: the consumer must first
			// act on this result (ack, nak or term) as in normal operation.
			// Cancelling now would look like a shutdown.
			time.AfterFunc(100*time.Millisecond, cancel)
		}
		return handle(attempt)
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
	retries := testutil.ToFloat64(metrics.TaskRetries)
	runUntil(t, c, task, 2, func(attempt int) error {
		if attempt == 1 {
			return providerDown
		}
		return nil
	})
	if d := testutil.ToFloat64(metrics.TaskRetries) - retries; d != 1 {
		t.Fatalf("task_retries_total +%v, want +1", d)
	}
}

// A task that keeps failing is tried MaxAttempts times, then dropped.
func TestConsumer_GivesUpAfterMaxAttempts(t *testing.T) {
	p, c := testPublisher(t), testConsumer(t)
	c.MaxAttempts = 3
	task := testTask(t)
	if err := p.Publish(context.Background(), task); err != nil {
		t.Fatal(err)
	}
	providerDown := errors.New("provider is down")
	giveUps := testutil.ToFloat64(metrics.TaskGiveUps)
	runUntil(t, c, task, 3, func(int) error { return providerDown })
	if d := testutil.ToFloat64(metrics.TaskGiveUps) - giveUps; d != 1 {
		t.Fatalf("task_give_ups_total +%v, want +1", d)
	}

	// Run again for longer than the retry delays: the task must not come back.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	c.Run(ctx, func(_ context.Context, got Task) error {
		if got.IdempotencyKey == task.IdempotencyKey {
			t.Error("task delivered after MaxAttempts")
		}
		return nil
	})
}

func TestRetryDelay(t *testing.T) {
	base, max := time.Second, 5*time.Minute
	cases := []struct {
		attempt int
		full    time.Duration // delay without jitter
	}{
		{1, time.Second},
		{2, 2 * time.Second},
		{3, 4 * time.Second},
		{9, 256 * time.Second},
		{10, max}, // 512s is over the cap
		{40, max}, // the shift would overflow
	}
	for _, tc := range cases {
		for range 100 { // jitter is random: check the bounds many times
			got := retryDelay(tc.attempt, base, max)
			if got < tc.full/2 || got > tc.full {
				t.Fatalf("attempt %d: delay %v, want between %v and %v", tc.attempt, got, tc.full/2, tc.full)
			}
		}
	}
}

// delivered is how many messages the server has handed to our consumer.
func delivered(t *testing.T, c *Consumer) uint64 {
	t.Helper()
	info, err := c.cons.Info(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return info.Delivered.Consumer
}

// While paused, the consumer takes nothing: tasks wait in the stream and
// spend no attempts. When the pause ends, they are handled.
func TestConsumer_PausedTakesNoTasks(t *testing.T) {
	p, c := testPublisher(t), testConsumer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	task := testTask(t)
	if err := p.Publish(ctx, task); err != nil {
		t.Fatal(err)
	}
	var paused atomic.Bool
	paused.Store(true)
	c.Paused = paused.Load
	before := delivered(t, c)

	var calls atomic.Int32
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.Run(ctx, func(_ context.Context, got Task) error {
			if got.IdempotencyKey == task.IdempotencyKey {
				calls.Add(1)
				time.AfterFunc(100*time.Millisecond, cancel)
			}
			return nil
		})
	}()

	time.Sleep(2 * time.Second)
	if n := delivered(t, c) - before; n != 0 {
		t.Fatalf("%d deliveries while paused, want 0", n)
	}
	// The queue's lag is visible even while nothing is taken.
	if g := testutil.ToFloat64(metrics.QueuePending); g < 1 {
		t.Fatalf("queue_pending_tasks %v while our task waits, want at least 1", g)
	}
	paused.Store(false)
	<-done
	if n := calls.Load(); n != 1 {
		t.Fatalf("task handled %d times after the pause, want 1", n)
	}
}

// A pause that begins in the middle of a batch: the rest of the batch is
// not handled until the pause ends.
func TestConsumer_PauseMidBatch(t *testing.T) {
	p, c := testPublisher(t), testConsumer(t)
	c.PausedRetry = 200 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	first, second := testTask(t), testTask(t)
	for _, task := range []Task{first, second} {
		if err := p.Publish(ctx, task); err != nil {
			t.Fatal(err)
		}
	}
	var paused atomic.Bool
	c.Paused = paused.Load

	var handledWhilePaused, secondDone atomic.Bool
	c.Run(ctx, func(_ context.Context, got Task) error {
		switch got.IdempotencyKey {
		case first.IdempotencyKey:
			// Like a breaker that opens on this call; it closes a second later.
			paused.Store(true)
			time.AfterFunc(time.Second, func() { paused.Store(false) })
		case second.IdempotencyKey:
			if paused.Load() {
				handledWhilePaused.Store(true)
			}
			secondDone.Store(true)
			time.AfterFunc(100*time.Millisecond, cancel)
		}
		return nil
	})
	if handledWhilePaused.Load() {
		t.Fatal("the second task was handled while paused")
	}
	if !secondDone.Load() {
		t.Fatal("the second task was never handled after the pause")
	}
}
