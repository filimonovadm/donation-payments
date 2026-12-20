package queue

import (
	"context"
	"fmt"
	"os"
	"testing"
)

// testStream is separate from Donations, so a running payment worker
// does not take messages from under the tests.
var testStream = Stream{Name: "DONATIONS_TEST", Subject: "test.donations.created"}

// Integration tests run against a real NATS server.
// Without TEST_NATS_URL they are skipped.
func testURL(t *testing.T) string {
	t.Helper()
	url := os.Getenv("TEST_NATS_URL")
	if url == "" {
		t.Skip("TEST_NATS_URL is not set")
	}
	return url
}

func testPublisher(t *testing.T) *Publisher {
	t.Helper()
	p, err := NewPublisher(context.Background(), testURL(t), testStream)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p
}

func streamMsgs(t *testing.T, p *Publisher) uint64 {
	t.Helper()
	s, err := p.js.Stream(context.Background(), testStream.Name)
	if err != nil {
		t.Fatal(err)
	}
	info, err := s.Info(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return info.State.Msgs
}

// The relay may publish the same outbox row twice. The stream must keep one copy.
func TestPublish_SameKeyStoredOnce(t *testing.T) {
	p := testPublisher(t)
	ctx := context.Background()
	task := Task{
		DonationID:     "00000000-0000-4000-8000-000000000001",
		IdempotencyKey: fmt.Sprintf("%s-%d", t.Name(), os.Getpid()),
	}

	before := streamMsgs(t, p)
	for range 2 {
		if err := p.Publish(ctx, task); err != nil {
			t.Fatal(err)
		}
	}
	if got := streamMsgs(t, p) - before; got != 1 {
		t.Fatalf("want 1 new message in the stream, got %d", got)
	}
}
