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
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// reconStore records what the reconciler decided for each donation.
type reconStore struct {
	stuck    []donation.Stuck
	statuses map[string]donation.Status
	requeued map[string]bool
}

func (s *reconStore) ListStuck(context.Context, time.Duration, time.Duration, int) ([]donation.Stuck, error) {
	return s.stuck, nil
}

func (s *reconStore) SetStatus(_ context.Context, id string, to donation.Status) (bool, error) {
	s.statuses[id] = to
	return true, nil
}

func (s *reconStore) Requeue(_ context.Context, id string, _ time.Duration) (bool, error) {
	s.requeued[id] = true
	return true, nil
}

// lookups answers Lookup by idempotency key and records the keys asked.
type lookups struct {
	answers map[string]error
	asked   []string
}

func (l *lookups) Lookup(_ context.Context, key string) error {
	l.asked = append(l.asked, key)
	return l.answers[key]
}

func newReconciler(stuck []donation.Stuck, answers map[string]error) (*Reconciler, *reconStore, *lookups) {
	st := &reconStore{stuck: stuck, statuses: map[string]donation.Status{}, requeued: map[string]bool{}}
	lk := &lookups{answers: answers}
	return &Reconciler{
		Store:         st,
		Provider:      lk,
		Log:           slog.New(slog.NewTextHandler(io.Discard, nil)),
		UnknownAfter:  5 * time.Minute,
		PendingAfter:  time.Hour,
		LookupTimeout: time.Second,
		Batch:         100,
	}, st, lk
}

func TestReconciler_Decisions(t *testing.T) {
	const (
		unknown = donation.StatusUnknown
		pending = donation.StatusPending
	)
	cases := []struct {
		name        string
		was         donation.Status
		provider    error
		wantStatus  donation.Status // "" means no status change
		wantRequeue bool
	}{
		{"unknown, charged", unknown, nil, donation.StatusSucceeded, false},
		{"unknown, declined", unknown, ErrDeclined, donation.StatusFailed, false},
		{"unknown, no charge: never reached the provider", unknown, ErrNoCharge, donation.StatusFailed, false},
		{"pending, charged", pending, nil, donation.StatusSucceeded, false},
		{"pending, declined", pending, ErrDeclined, donation.StatusFailed, false},
		{"pending, no charge: task requeued", pending, ErrNoCharge, "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, st, lk := newReconciler(
				[]donation.Stuck{{ID: "d1", IdempotencyKey: "k1", Status: tc.was}},
				map[string]error{"k1": tc.provider},
			)
			byReconciler := metrics.StatusChanges.WithLabelValues(string(tc.wantStatus), "reconciler")
			requeues := testutil.ToFloat64(metrics.ReconcileRequeues)
			before := testutil.ToFloat64(byReconciler)
			if err := r.RunOnce(context.Background()); err != nil {
				t.Fatal(err)
			}
			if tc.wantStatus != "" && testutil.ToFloat64(byReconciler)-before != 1 {
				t.Errorf("status change by reconciler not counted")
			}
			if tc.wantRequeue && testutil.ToFloat64(metrics.ReconcileRequeues)-requeues != 1 {
				t.Errorf("requeue not counted")
			}
			if len(lk.asked) != 1 || lk.asked[0] != "k1" {
				t.Fatalf("provider asked about %v, want [k1]", lk.asked)
			}
			if got := st.statuses["d1"]; got != tc.wantStatus {
				t.Errorf("status %q, want %q", got, tc.wantStatus)
			}
			if got := st.requeued["d1"]; got != tc.wantRequeue {
				t.Errorf("requeued %v, want %v", got, tc.wantRequeue)
			}
		})
	}
}

// A failed lookup says nothing about the charge: no status change, no
// requeue. And the pass stops there instead of asking about the rest.
func TestReconciler_TemporaryErrorChangesNothingAndStops(t *testing.T) {
	r, st, lk := newReconciler(
		[]donation.Stuck{
			{ID: "d1", IdempotencyKey: "k1", Status: donation.StatusUnknown},
			{ID: "d2", IdempotencyKey: "k2", Status: donation.StatusPending},
		},
		map[string]error{"k1": errors.New("provider answered 503")},
	)
	if err := r.RunOnce(context.Background()); err == nil {
		t.Fatal("want the lookup error")
	}
	if len(st.statuses) != 0 || len(st.requeued) != 0 {
		t.Fatalf("changed after a failed lookup: statuses %v, requeued %v", st.statuses, st.requeued)
	}
	if len(lk.asked) != 1 {
		t.Fatalf("asked about %v; the pass must stop at the first failure", lk.asked)
	}
}
