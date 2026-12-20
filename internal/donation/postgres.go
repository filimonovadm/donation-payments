package donation

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Postgres struct {
	pool *pgxpool.Pool
}

func NewPostgres(ctx context.Context, dsn string) (*Postgres, error) {
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}
	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := pool.Ping(pingCtx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping: %w", err)
	}
	return &Postgres{pool: pool}, nil
}

func (p *Postgres) Close() { p.pool.Close() }

func (p *Postgres) Ping(ctx context.Context) error { return p.pool.Ping(ctx) }

const cols = `id, amount_minor, currency, campaign_id, status, created_at`

// Create опирается на уникальный индекс по idempotency_key.
// ON CONFLICT DO NOTHING: если строка с ключом уже есть (или её прямо сейчас
// вставляет параллельный запрос), вставка ничего не делает и не возвращает строк.
// Тогда читаем существующую запись и сравниваем хеш запроса.
//
// Новый донат и его задача в outbox пишутся в одной транзакции:
// либо сохраняются оба, либо ни один. Так донат не останется без задачи.
func (p *Postgres) Create(ctx context.Context, key, hash string, n NewDonation) (Donation, bool, error) {
	const insert = `
INSERT INTO donations (idempotency_key, request_hash, amount_minor, currency, campaign_id)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (idempotency_key) DO NOTHING
RETURNING ` + cols
	const insertOutbox = `INSERT INTO outbox (donation_id, idempotency_key) VALUES ($1, $2)`

	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return Donation{}, false, fmt.Errorf("begin: %w", err)
	}
	// Rollback после Commit ничего не делает, поэтому его можно звать всегда.
	defer tx.Rollback(ctx)

	d, err := scan(tx.QueryRow(ctx, insert, key, hash, n.AmountMinor, n.Currency, n.CampaignID))
	if err == nil {
		if _, err := tx.Exec(ctx, insertOutbox, d.ID, key); err != nil {
			return Donation{}, false, fmt.Errorf("insert outbox: %w", err)
		}
		if err := tx.Commit(ctx); err != nil {
			return Donation{}, false, fmt.Errorf("commit: %w", err)
		}
		return d, true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return Donation{}, false, fmt.Errorf("insert: %w", err)
	}
	// Ключ уже занят: в этой транзакции писать нечего, закрываем её
	// и читаем существующую запись обычным запросом.
	tx.Rollback(ctx)

	const sel = `SELECT ` + cols + `, request_hash FROM donations WHERE idempotency_key = $1`
	var existingHash string
	row := p.pool.QueryRow(ctx, sel, key)
	var s Donation
	var status string
	var cur string
	if err := row.Scan(&s.ID, &s.AmountMinor, &cur, &s.CampaignID, &status, &s.CreatedAt, &existingHash); err != nil {
		return Donation{}, false, fmt.Errorf("select existing: %w", err)
	}
	s.Currency, s.Status = cur, Status(status)
	if existingHash != hash {
		return Donation{}, false, ErrKeyReuse
	}
	return s, false, nil
}

func (p *Postgres) Get(ctx context.Context, id string) (Donation, error) {
	d, err := scan(p.pool.QueryRow(ctx, `SELECT `+cols+` FROM donations WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return Donation{}, ErrNotFound
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "22P02" { // неверный формат uuid
		return Donation{}, ErrNotFound
	}
	if err != nil {
		return Donation{}, fmt.Errorf("get: %w", err)
	}
	return d, nil
}

func scan(row pgx.Row) (Donation, error) {
	var d Donation
	var status string
	err := row.Scan(&d.ID, &d.AmountMinor, &d.Currency, &d.CampaignID, &status, &d.CreatedAt)
	d.Status = Status(status)
	return d, err
}
