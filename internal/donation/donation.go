// Package donation defines a donation and its store.
package donation

import (
	"context"
	"errors"
	"time"
)

type Status string

const (
	StatusPending   Status = "pending"
	StatusSucceeded Status = "succeeded" // final
	StatusFailed    Status = "failed"    // final
	// StatusUnknown: the provider timed out; resolved by webhook or
	// reconciliation, never by charging again.
	StatusUnknown Status = "unknown"
)

type Donation struct {
	ID          string    `json:"id"`
	AmountMinor int64     `json:"amount_minor"`
	Currency    string    `json:"currency"`
	CampaignID  string    `json:"campaign_id"`
	Status      Status    `json:"status"`
	CreatedAt   time.Time `json:"created_at"`
}

// Input: field order and tags feed the request hash.
type Input struct {
	AmountMinor int64  `json:"amount_minor"`
	Currency    string `json:"currency"`
	CampaignID  string `json:"campaign_id"`
}

var (
	ErrKeyReuse = errors.New("idempotency key reused with a different request")
	ErrNotFound = errors.New("donation not found")
)

type ProviderEvent struct {
	ID             string // may arrive again
	IdempotencyKey string
	Status         Status
	Payload        []byte // raw body
}

type Store interface {
	// Create returns the earlier donation and false for a repeated key.
	Create(ctx context.Context, key, requestHash string, n Input) (d Donation, created bool, err error)
	Get(ctx context.Context, id string) (Donation, error)
	Ping(ctx context.Context) error
	// ApplyEvent: duplicate means the event was seen; changed means the
	// status moved.
	ApplyEvent(ctx context.Context, ev ProviderEvent) (duplicate, changed bool, err error)
}
