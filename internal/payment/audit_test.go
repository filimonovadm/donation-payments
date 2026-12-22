package payment

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/filimonovadm/donation-payments/internal/donation"
)

type fakeReport struct {
	charges []ProviderCharge
	err     error
	since   time.Time
}

func (f *fakeReport) Charges(_ context.Context, since time.Time) ([]ProviderCharge, error) {
	f.since = since
	return f.charges, f.err
}

type fakeStatuses map[string]donation.Status

func (f fakeStatuses) Statuses(_ context.Context, ids []string) (map[string]donation.Status, error) {
	out := map[string]donation.Status{}
	for _, id := range ids {
		if st, ok := f[id]; ok {
			out[id] = st
		}
	}
	return out, nil
}

func TestAuditor(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	recent, old := now.Add(-time.Minute), now.Add(-time.Hour)
	paid := func(id string, at time.Time) ProviderCharge {
		return ProviderCharge{DonationID: id, Status: "succeeded", Created: at}
	}
	declined := func(id string) ProviderCharge {
		return ProviderCharge{DonationID: id, Status: "declined", Created: old}
	}

	for _, tc := range []struct {
		name    string
		charges []ProviderCharge
		ours    fakeStatuses
		want    Mismatches
	}{
		{"paid and shown paid", []ProviderCharge{paid("d1", old)}, fakeStatuses{"d1": donation.StatusSucceeded}, Mismatches{}},
		{"declined and shown failed", []ProviderCharge{declined("d1")}, fakeStatuses{"d1": donation.StatusFailed}, Mismatches{}},
		{"charged twice", []ProviderCharge{paid("d1", old), paid("d1", recent)}, fakeStatuses{"d1": donation.StatusSucceeded}, Mismatches{ChargedTwice: 1}},
		{"a decline and a charge is one charge", []ProviderCharge{declined("d1"), paid("d1", old)}, fakeStatuses{"d1": donation.StatusSucceeded}, Mismatches{}},
		{"charged but shown failed", []ProviderCharge{paid("d1", recent)}, fakeStatuses{"d1": donation.StatusFailed}, Mismatches{ChargedNotShownPaid: 1}},
		{"charged for a donation we do not have", []ProviderCharge{paid("d9", recent)}, fakeStatuses{}, Mismatches{ChargedNotShownPaid: 1}},
		{"charged and unknown for a minute: still settling", []ProviderCharge{paid("d1", recent)}, fakeStatuses{"d1": donation.StatusUnknown}, Mismatches{}},
		{"charged and unknown for an hour", []ProviderCharge{paid("d1", old)}, fakeStatuses{"d1": donation.StatusUnknown}, Mismatches{ChargedNotShownPaid: 1}},
		{"charged and pending for an hour", []ProviderCharge{paid("d1", old)}, fakeStatuses{"d1": donation.StatusPending}, Mismatches{ChargedNotShownPaid: 1}},
		{"charged twice and shown failed", []ProviderCharge{paid("d1", old), paid("d1", old)}, fakeStatuses{"d1": donation.StatusFailed}, Mismatches{ChargedTwice: 1, ChargedNotShownPaid: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rep := &fakeReport{charges: tc.charges}
			a := &Auditor{Store: tc.ours, Provider: rep, Window: 24 * time.Hour, Grace: 30 * time.Minute, Timeout: time.Second, now: func() time.Time { return now }}
			got, err := a.RunOnce(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
			if !rep.since.Equal(now.Add(-24 * time.Hour)) {
				t.Fatalf("report read since %v, want the 24 h window", rep.since)
			}
		})
	}
}

// A failed report must not read as "no mismatches".
func TestAuditor_ReportErrorIsAnError(t *testing.T) {
	a := &Auditor{Store: fakeStatuses{}, Provider: &fakeReport{err: errors.New("503")}, Window: time.Hour, Timeout: time.Second}
	if _, err := a.RunOnce(context.Background()); err == nil {
		t.Fatal("want an error when the provider report fails")
	}
}
