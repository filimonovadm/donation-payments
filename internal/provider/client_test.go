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
