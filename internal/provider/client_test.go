package provider

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/filimonovadm/donation-payments/internal/donation"
	"github.com/filimonovadm/donation-payments/internal/mockprovider"
	"github.com/filimonovadm/donation-payments/internal/payment"
)

// The client is tested against the real mock provider handler.
func newClient(t *testing.T, cfg mockprovider.Config) *Client {
	t.Helper()
	ts := httptest.NewServer(mockprovider.New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil))).Routes())
	t.Cleanup(ts.Close)
	return New(ts.URL)
}

var d = donation.Donation{ID: "d1", AmountMinor: 1000, Currency: "EUR"}

func TestCharge(t *testing.T) {
	cases := []struct {
		name    string
		cfg     mockprovider.Config
		timeout time.Duration
		check   func(error) bool
	}{
		{"success", mockprovider.Config{}, time.Second,
			func(err error) bool { return err == nil }},
		{"decline", mockprovider.Config{DeclineRate: 1}, time.Second,
			func(err error) bool { return errors.Is(err, payment.ErrDeclined) }},
		{"503 is a plain error, retried", mockprovider.Config{ErrorRate: 1}, time.Second,
			func(err error) bool {
				return err != nil && !errors.Is(err, payment.ErrDeclined) && !errors.Is(err, context.DeadlineExceeded)
			}},
		{"held answer is a deadline", mockprovider.Config{TimeoutRate: 1, HangFor: time.Minute}, 100 * time.Millisecond,
			func(err error) bool { return errors.Is(err, context.DeadlineExceeded) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newClient(t, tc.cfg)
			ctx, cancel := context.WithTimeout(context.Background(), tc.timeout)
			defer cancel()
			if err := c.Charge(ctx, "k1", d); !tc.check(err) {
				t.Fatalf("unexpected result: %v", err)
			}
		})
	}
}

// The client must send the idempotency key: two calls with the same key
// are one charge, and the same key with another amount is refused.
func TestCharge_SendsIdempotencyKey(t *testing.T) {
	c := newClient(t, mockprovider.Config{})
	ctx := context.Background()
	if err := c.Charge(ctx, "k1", d); err != nil {
		t.Fatal(err)
	}
	other := d
	other.AmountMinor = 5000
	if err := c.Charge(ctx, "k1", other); err == nil {
		t.Fatal("want an error: the provider must see the same key with a different amount")
	}
}

func TestLookup(t *testing.T) {
	ctx := context.Background()

	t.Run("unknown key is no charge", func(t *testing.T) {
		c := newClient(t, mockprovider.Config{})
		if err := c.Lookup(ctx, "never-used"); !errors.Is(err, payment.ErrNoCharge) {
			t.Fatalf("got %v, want ErrNoCharge", err)
		}
	})

	t.Run("succeeded and declined charges", func(t *testing.T) {
		ok := newClient(t, mockprovider.Config{})
		if err := ok.Charge(ctx, "k1", d); err != nil {
			t.Fatal(err)
		}
		if err := ok.Lookup(ctx, "k1"); err != nil {
			t.Fatalf("succeeded charge: got %v, want nil", err)
		}
		declining := newClient(t, mockprovider.Config{DeclineRate: 1})
		_ = declining.Charge(ctx, "k1", d)
		if err := declining.Lookup(ctx, "k1"); !errors.Is(err, payment.ErrDeclined) {
			t.Fatalf("declined charge: got %v, want ErrDeclined", err)
		}
	})

	// The case the lookup exists for: our call timed out, but the money was taken.
	t.Run("charge that timed out is found", func(t *testing.T) {
		c := newClient(t, mockprovider.Config{TimeoutRate: 1, HangFor: time.Minute})
		tctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
		defer cancel()
		if err := c.Charge(tctx, "k1", d); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("charge: got %v, want a deadline", err)
		}
		if err := c.Lookup(ctx, "k1"); err != nil {
			t.Fatalf("lookup after timeout: got %v, want nil (charged)", err)
		}
	})

	// A 503 says nothing about the charge: it must not read as "no charge",
	// or reconciliation would fail a donation that was paid.
	t.Run("503 is a plain error, not no charge", func(t *testing.T) {
		c := newClient(t, mockprovider.Config{ErrorRate: 1})
		err := c.Lookup(ctx, "k1")
		if err == nil || errors.Is(err, payment.ErrNoCharge) {
			t.Fatalf("got %v, want a plain error", err)
		}
	})

	t.Run("key is escaped in the path", func(t *testing.T) {
		c := newClient(t, mockprovider.Config{})
		key := "a/b c?d"
		if err := c.Charge(ctx, key, d); err != nil {
			t.Fatal(err)
		}
		if err := c.Lookup(ctx, key); err != nil {
			t.Fatalf("got %v, want nil", err)
		}
	})
}

func TestCharges_ReportSinceTime(t *testing.T) {
	c := newClient(t, mockprovider.Config{})
	ctx := context.Background()
	before := time.Now().Add(-time.Second)
	if err := c.Charge(ctx, "k1", d); err != nil {
		t.Fatal(err)
	}
	got, err := c.Charges(ctx, before)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].DonationID != d.ID || got[0].Status != "succeeded" || got[0].Created.Before(before) {
		t.Fatalf("report since before the charge: got %+v, want the one charge", got)
	}
	got, err = c.Charges(ctx, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("report since a later time: got %d charges, want none", len(got))
	}
}
