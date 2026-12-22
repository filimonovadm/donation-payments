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
	"time"

	"github.com/filimonovadm/donation-payments/internal/donation"
	"github.com/filimonovadm/donation-payments/internal/payment"
)

type Client struct {
	baseURL string
	http    *http.Client
}

// New sets no timeout: the caller's ctx (ChargeTimeout) is the only one.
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

// Charge: nil, ErrDeclined, a wrapped DeadlineExceeded, or a plain error.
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

// Lookup: nil, ErrDeclined, ErrNoCharge only on 404, or a plain error.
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

// Charges reads the provider's report of charges created since the given time.
func (c *Client) Charges(ctx context.Context, since time.Time) ([]payment.ProviderCharge, error) {
	u := c.baseURL + "/charges?since=" + url.QueryEscape(since.UTC().Format(time.RFC3339))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("report request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("provider answered %d: %s", resp.StatusCode, bytes.TrimSpace(msg))
	}
	var out []payment.ProviderCharge
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode report: %w", err)
	}
	return out, nil
}
