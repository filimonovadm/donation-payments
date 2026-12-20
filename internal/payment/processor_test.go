package payment

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/filimonovadm/donation-payments/internal/donation"
	"github.com/filimonovadm/donation-payments/internal/metrics"
	"github.com/filimonovadm/donation-payments/internal/queue"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

type fakeStore struct {
	donations map[string]donation.Donation
	getErr    error
	setErr    error
}

func (s *fakeStore) Get(_ context.Context, id string) (donation.Donation, error) {
	if s.getErr != nil {
		return donation.Donation{}, s.getErr
	}
	d, ok := s.donations[id]
	if !ok {
		return donation.Donation{}, donation.ErrNotFound
	}
	return d, nil
}

// Transition rules are tested against Postgres; the fake just stores the status.
func (s *fakeStore) SetStatus(_ context.Context, id string, to donation.Status) (bool, error) {
	if s.setErr != nil {
		return false, s.setErr
	}
	d := s.donations[id]
	d.Status = to
	s.donations[id] = d
	return true, nil
}

type fakeProvider struct {
	err   error
	block bool // wait until the call's context is done, like a hung provider
	calls int
	key   string
}

func (p *fakeProvider) Charge(ctx context.Context, key string, _ donation.Donation) error {
	p.calls++
	p.key = key
	if p.block {
		<-ctx.Done()
		return ctx.Err()
	}
	return p.err
}

const id = "00000000-0000-4000-8000-000000000003"

func TestHandle(t *testing.T) {
	cases := []struct {
		name        string
		status      donation.Status // status before the task
		providerErr error
		block       bool
		getErr      error
		setErr      error
		wantErr     bool // true: the task is retried
		wantCalls   int
		wantStatus  donation.Status
	}{
		{name: "success", status: donation.StatusPending, wantCalls: 1, wantStatus: donation.StatusSucceeded},
		{name: "declined", status: donation.StatusPending, providerErr: ErrDeclined, wantCalls: 1, wantStatus: donation.StatusFailed},
		{name: "provider timeout is unknown, not retried", status: donation.StatusPending, providerErr: ErrTimeout, wantCalls: 1, wantStatus: donation.StatusUnknown},
		{name: "hung provider is unknown, not retried", status: donation.StatusPending, block: true, wantCalls: 1, wantStatus: donation.StatusUnknown},
		{name: "temporary error is retried", status: donation.StatusPending, providerErr: errors.New("503"), wantErr: true, wantCalls: 1, wantStatus: donation.StatusPending},
		{name: "open breaker is retried", status: donation.StatusPending, providerErr: ErrBreakerOpen, wantErr: true, wantCalls: 1, wantStatus: donation.StatusPending},
		{name: "already succeeded is not charged again", status: donation.StatusSucceeded, wantCalls: 0, wantStatus: donation.StatusSucceeded},
		{name: "unknown is not charged again", status: donation.StatusUnknown, wantCalls: 0, wantStatus: donation.StatusUnknown},
		{name: "database down before charge is retried", status: donation.StatusPending, getErr: errors.New("db down"), wantErr: true, wantCalls: 0, wantStatus: donation.StatusPending},
		{name: "status not saved is retried", status: donation.StatusPending, setErr: errors.New("db down"), wantErr: true, wantCalls: 1, wantStatus: donation.StatusPending},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &fakeStore{
				donations: map[string]donation.Donation{id: {ID: id, Status: tc.status}},
				getErr:    tc.getErr,
				setErr:    tc.setErr,
			}
			prov := &fakeProvider{err: tc.providerErr, block: tc.block}
			p := &Processor{
				Store:         store,
				Provider:      prov,
				Log:           slog.New(slog.NewTextHandler(io.Discard, nil)),
				ChargeTimeout: 50 * time.Millisecond,
			}
			task := queue.Task{DonationID: id, IdempotencyKey: "key-1"}
			byWorker := metrics.StatusChanges.WithLabelValues(string(tc.wantStatus), "worker")
			before := testutil.ToFloat64(byWorker)

			err := p.Handle(context.Background(), task)

			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, want error: %v", err, tc.wantErr)
			}
			if prov.calls != tc.wantCalls {
				t.Fatalf("provider calls = %d, want %d", prov.calls, tc.wantCalls)
			}
			if prov.calls > 0 && prov.key != task.IdempotencyKey {
				t.Fatalf("provider got key %q, want %q", prov.key, task.IdempotencyKey)
			}
			if got := store.donations[id].Status; got != tc.wantStatus {
				t.Fatalf("status = %s, want %s", got, tc.wantStatus)
			}
			// The SLI counts a status change once, by what made it.
			wantDelta := 0.0
			if tc.wantStatus != tc.status {
				wantDelta = 1
			}
			if d := testutil.ToFloat64(byWorker) - before; d != wantDelta {
				t.Fatalf("status changes by worker +%v, want +%v", d, wantDelta)
			}
		})
	}
}

// A task for a donation that does not exist is dropped, not retried forever.
func TestHandle_MissingDonationIsDropped(t *testing.T) {
	prov := &fakeProvider{}
	p := &Processor{
		Store:         &fakeStore{donations: map[string]donation.Donation{}},
		Provider:      prov,
		Log:           slog.New(slog.NewTextHandler(io.Discard, nil)),
		ChargeTimeout: time.Second,
	}
	if err := p.Handle(context.Background(), queue.Task{DonationID: id, IdempotencyKey: "k"}); err != nil {
		t.Fatalf("want nil, got %v", err)
	}
	if prov.calls != 0 {
		t.Fatal("provider called for a missing donation")
	}
}

// On shutdown the call is cancelled. That is not "unknown": nothing is
// decided, and the task goes back to the queue.
func TestHandle_ShutdownIsRetriedNotUnknown(t *testing.T) {
	store := &fakeStore{donations: map[string]donation.Donation{id: {ID: id, Status: donation.StatusPending}}}
	p := &Processor{
		Store:         store,
		Provider:      &fakeProvider{block: true},
		Log:           slog.New(slog.NewTextHandler(io.Discard, nil)),
		ChargeTimeout: time.Minute,
	}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(20*time.Millisecond, cancel)

	if err := p.Handle(ctx, queue.Task{DonationID: id, IdempotencyKey: "k"}); err == nil {
		t.Fatal("want error (retry), got nil")
	}
	if got := store.donations[id].Status; got != donation.StatusPending {
		t.Fatalf("status = %s, want pending", got)
	}
}
