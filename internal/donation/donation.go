// Package donation описывает пожертвование и хранилище для него.
package donation

import (
	"context"
	"errors"
	"time"
)

type Status string

const StatusPending Status = "pending"

type Donation struct {
	ID          string    `json:"id"`
	AmountMinor int64     `json:"amount_minor"`
	Currency    string    `json:"currency"`
	CampaignID  string    `json:"campaign_id"`
	Status      Status    `json:"status"`
	CreatedAt   time.Time `json:"created_at"`
}

// NewDonation — то, что присылает клиент. Порядок и теги полей влияют на
// хеш запроса, поэтому их нельзя менять без причины.
type NewDonation struct {
	AmountMinor int64  `json:"amount_minor"`
	Currency    string `json:"currency"`
	CampaignID  string `json:"campaign_id"`
}

var (
	// ErrKeyReuse: тот же ключ идемпотентности уже использован с другим телом запроса.
	ErrKeyReuse = errors.New("idempotency key reused with a different request")
	ErrNotFound = errors.New("donation not found")
)

type Store interface {
	// Create создаёт донат. Если ключ уже встречался с тем же запросом,
	// возвращает ранее созданный донат и created=false.
	Create(ctx context.Context, key, requestHash string, n NewDonation) (d Donation, created bool, err error)
	Get(ctx context.Context, id string) (Donation, error)
	Ping(ctx context.Context) error
}
