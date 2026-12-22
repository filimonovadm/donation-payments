package payment

import (
	"context"
	"fmt"
	"time"

	"github.com/filimonovadm/donation-payments/internal/donation"
	"github.com/filimonovadm/donation-payments/internal/metrics"
)

// ProviderCharge is one line of the provider's report.
type ProviderCharge struct {
	DonationID string    `json:"donation_id"`
	Status     string    `json:"status"` // "succeeded" or "declined"
	Created    time.Time `json:"created"`
}

type Reporter interface {
	Charges(ctx context.Context, since time.Time) ([]ProviderCharge, error)
}

type AuditStore interface {
	Statuses(ctx context.Context, ids []string) (map[string]donation.Status, error)
}

// Mismatches between the provider's records and ours, per donation.
type Mismatches struct {
	ChargedTwice        int // two or more successful charges for one donation
	ChargedNotShownPaid int // charged, but ours is failed, missing, or still open after Grace
}

// Auditor compares the provider's report with our records. Reconciliation
// asks about open donations only; this also sees settled ones.
type Auditor struct {
	Store    AuditStore
	Provider Reporter
	// Window: how far back the report is read.
	Window time.Duration
	// Grace: how long a charged donation may stay pending or unknown.
	Grace   time.Duration
	Timeout time.Duration
	now     func() time.Time
}

func (a *Auditor) RunOnce(ctx context.Context) (Mismatches, error) {
	now := time.Now()
	if a.now != nil {
		now = a.now()
	}
	ctx, cancel := context.WithTimeout(ctx, a.Timeout)
	defer cancel()

	charges, err := a.Provider.Charges(ctx, now.Add(-a.Window))
	if err != nil {
		return Mismatches{}, fmt.Errorf("provider report: %w", err)
	}
	paid := map[string]int{}            // successful charges per donation
	firstPaid := map[string]time.Time{} // earliest of them
	for _, c := range charges {
		if c.Status != "succeeded" {
			continue
		}
		paid[c.DonationID]++
		if t, ok := firstPaid[c.DonationID]; !ok || c.Created.Before(t) {
			firstPaid[c.DonationID] = c.Created
		}
	}
	if len(paid) == 0 {
		metrics.ProviderMismatches.WithLabelValues("charged_twice").Set(0)
		metrics.ProviderMismatches.WithLabelValues("charged_not_shown_paid").Set(0)
		return Mismatches{}, nil
	}
	ids := make([]string, 0, len(paid))
	for id := range paid {
		ids = append(ids, id)
	}
	ours, err := a.Store.Statuses(ctx, ids)
	if err != nil {
		return Mismatches{}, err
	}

	var m Mismatches
	for id, n := range paid {
		if n > 1 {
			m.ChargedTwice++
		}
		switch st, found := ours[id]; {
		case !found, st == donation.StatusFailed:
			m.ChargedNotShownPaid++
		case st == donation.StatusPending || st == donation.StatusUnknown:
			if now.Sub(firstPaid[id]) > a.Grace {
				m.ChargedNotShownPaid++
			}
		}
	}
	metrics.ProviderMismatches.WithLabelValues("charged_twice").Set(float64(m.ChargedTwice))
	metrics.ProviderMismatches.WithLabelValues("charged_not_shown_paid").Set(float64(m.ChargedNotShownPaid))
	return m, nil
}
