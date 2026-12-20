// Package provider is the HTTP client for the payment provider's API.
package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"

	"github.com/filimonovadm/donation-payments/internal/donation"
	"github.com/filimonovadm/donation-payments/internal/payment"
)

// Client implements payment.Provider.
type Client struct {
	baseURL string
	http    *http.Client
}

// New returns a client for the provider at baseURL. It sets no timeout of
// its own: the caller limits each call through ctx (payment.Processor's
// ChargeTimeout), so there is one place that decides what "too slow" is.
func New(baseURL string) *Client {
	return &Client{baseURL: baseURL, http: &http.Client{}}
}

type chargeRequest struct {
	DonationID  string `json:"donation_id"`
	AmountMinor int64  `json:"amount_minor"`
	Currency    string `json:"currency"`
}

type chargeResponse struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

// Charge asks the provider to charge d under idempotencyKey.
//
//   - 200 succeeded: nil.
//   - 200 declined: payment.ErrDeclined.
//   - ctx ran out: the error wraps context.DeadlineExceeded; the request may
//     have reached the provider, so the processor marks the donation unknown.
//   - no connection, 5xx, anything else: a plain error, retried later.
func (c *Client) Charge(ctx context.Context, idempotencyKey string, d donation.Donation) error {
	body, err := json.Marshal(chargeRequest{DonationID: d.ID, AmountMinor: d.AmountMinor, Currency: d.Currency})
	if err != nil {
		return fmt.Errorf("marshal charge: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/charges", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", idempotencyKey)

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("charge request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512)) // for the log only
		return fmt.Errorf("provider answered %d: %s", resp.StatusCode, bytes.TrimSpace(msg))
	}
	return decodeStatus(resp.Body)
}

// Lookup asks the provider what happened to the charge made under
// idempotencyKey. It answers like Charge: nil for succeeded,
// payment.ErrDeclined for declined, payment.ErrNoCharge if the provider
// never charged this key, and any other error for a temporary failure.
func (c *Client) Lookup(ctx context.Context, idempotencyKey string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/charges/"+url.PathEscape(idempotencyKey), nil)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("lookup request: %w", err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
		return decodeStatus(resp.Body)
	case http.StatusNotFound:
		return payment.ErrNoCharge
	default:
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("provider answered %d: %s", resp.StatusCode, bytes.TrimSpace(msg))
	}
}

// decodeStatus turns a charge in the response body into nil or ErrDeclined.
func decodeStatus(body io.Reader) error {
	var cr chargeResponse
	if err := json.NewDecoder(body).Decode(&cr); err != nil {
		return fmt.Errorf("decode charge: %w", err)
	}
	switch cr.Status {
	case "succeeded":
		return nil
	case "declined":
		return payment.ErrDeclined
	default:
		return fmt.Errorf("unexpected charge status %q", cr.Status)
	}
}
