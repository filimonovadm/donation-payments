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

const cols = `id, amount_minor, currency, campaign_id, status, created_at`

// Create inserts the donation and its outbox task in one transaction. With
// ON CONFLICT on the unique key only one of concurrent requests inserts;
// the others read that row.
func (p *Postgres) Create(ctx context.Context, key, hash string, n Input) (Donation, bool, error) {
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
	defer tx.Rollback(ctx) // no-op after Commit

	d, err := scan(tx.QueryRow(ctx, insert, key, hash, n.AmountMinor, n.Currency, n.CampaignID))
	if errors.Is(err, pgx.ErrNoRows) {
		tx.Rollback(ctx) // free the connection before reading
		existing, err := p.findByKey(ctx, key, hash)
		return existing, false, err
	}
	if err != nil {
		return Donation{}, false, fmt.Errorf("insert: %w", err)
	}
	if _, err := tx.Exec(ctx, insertOutbox, d.ID, key); err != nil {
		return Donation{}, false, fmt.Errorf("insert outbox: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return Donation{}, false, fmt.Errorf("commit: %w", err)
	}
	return d, true, nil
}

// findByKey returns the earlier donation, or ErrKeyReuse if its body differed.
func (p *Postgres) findByKey(ctx context.Context, key, hash string) (Donation, error) {
	const sel = `SELECT ` + cols + `, request_hash FROM donations WHERE idempotency_key = $1`
	var existingHash string
	d, err := scan(p.pool.QueryRow(ctx, sel, key), &existingHash)
	if err != nil {
		return Donation{}, fmt.Errorf("select existing: %w", err)
	}
	if existingHash != hash {
		return Donation{}, ErrKeyReuse
	}
	return d, nil
}

func (p *Postgres) Get(ctx context.Context, id string) (Donation, error) {
	d, err := scan(p.pool.QueryRow(ctx, `SELECT `+cols+` FROM donations WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return Donation{}, ErrNotFound
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "22P02" { // not a valid uuid
		return Donation{}, ErrNotFound
	}
	if err != nil {
		return Donation{}, fmt.Errorf("get: %w", err)
	}
	return d, nil
}

// allowedFrom: the statuses each result status may replace.
// succeeded and failed are final.
var allowedFrom = map[Status][]string{
	StatusSucceeded: {string(StatusPending), string(StatusUnknown)},
	StatusFailed:    {string(StatusPending), string(StatusUnknown)},
	StatusUnknown:   {string(StatusPending)},
}

// SetStatus reports whether it changed the status. Check and change are one
// UPDATE, so of two racing writers only one wins.
func (p *Postgres) SetStatus(ctx context.Context, id string, to Status) (bool, error) {
	from, ok := allowedFrom[to]
	if !ok {
		return false, fmt.Errorf("set status: %q is not a result status", to)
	}
	const upd = `UPDATE donations SET status = $2, status_changed_at = now() WHERE id = $1 AND status = ANY($3)`
	tag, err := p.pool.Exec(ctx, upd, id, string(to), from)
	if err != nil {
		return false, fmt.Errorf("set status: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// scan reads cols, then any extra columns in order.
func scan(row pgx.Row, extra ...any) (Donation, error) {
	var d Donation
	var status string
	dest := []any{&d.ID, &d.AmountMinor, &d.Currency, &d.CampaignID, &status, &d.CreatedAt}
	err := row.Scan(append(dest, extra...)...)
	d.Status = Status(status)
	return d, err
}

type OutboxItem struct {
	ID             int64
	DonationID     string
	IdempotencyKey string
}

// PublishOutbox publishes up to limit rows and marks them. SKIP LOCKED lets
// other replicas skip rows taken here. On a publish error it stops and keeps
// what is marked; a row published twice is dropped by the queue's dedup.
func (p *Postgres) PublishOutbox(ctx context.Context, limit int, publish func(context.Context, OutboxItem) error) (int, error) {
	const sel = `
SELECT id, donation_id, idempotency_key FROM outbox
WHERE published_at IS NULL
ORDER BY id
LIMIT $1
FOR UPDATE SKIP LOCKED`
	const mark = `UPDATE outbox SET published_at = now() WHERE id = $1`

	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback(ctx)

	rows, err := tx.Query(ctx, sel, limit)
	if err != nil {
		return 0, fmt.Errorf("select outbox: %w", err)
	}
	items, err := pgx.CollectRows(rows, pgx.RowToStructByPos[OutboxItem])
	if err != nil {
		return 0, fmt.Errorf("read outbox: %w", err)
	}

	published := 0
	var publishErr error
	for _, it := range items {
		if err := publish(ctx, it); err != nil {
			publishErr = fmt.Errorf("publish %s: %w", it.IdempotencyKey, err)
			break
		}
		if _, err := tx.Exec(ctx, mark, it.ID); err != nil {
			return 0, fmt.Errorf("mark published: %w", err)
		}
		published++
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit: %w", err)
	}
	return published, publishErr
}

type Stuck struct {
	ID             string
	IdempotencyKey string
	Status         Status
}

// ListStuck: unknown longer than unknownAfter (a charge may still be in
// progress), and pending whose task was published longer than pendingAfter
// ago. A task still in the outbox is not stuck.
func (p *Postgres) ListStuck(ctx context.Context, unknownAfter, pendingAfter time.Duration, limit int) ([]Stuck, error) {
	const sel = `
SELECT d.id, d.idempotency_key, d.status
FROM donations d
JOIN outbox o ON o.donation_id = d.id
WHERE (d.status = 'unknown' AND d.status_changed_at < now() - make_interval(secs => $1))
   OR (d.status = 'pending' AND o.published_at < now() - make_interval(secs => $2))
ORDER BY d.created_at
LIMIT $3`
	rows, err := p.pool.Query(ctx, sel, unknownAfter.Seconds(), pendingAfter.Seconds(), limit)
	if err != nil {
		return nil, fmt.Errorf("list stuck: %w", err)
	}
	items, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Stuck])
	if err != nil {
		return nil, fmt.Errorf("read stuck: %w", err)
	}
	return items, nil
}

// Statuses returns the status of each listed donation that exists.
func (p *Postgres) Statuses(ctx context.Context, ids []string) (map[string]Status, error) {
	rows, err := p.pool.Query(ctx, `SELECT id, status FROM donations WHERE id = ANY($1::uuid[])`, ids)
	if err != nil {
		return nil, fmt.Errorf("statuses: %w", err)
	}
	defer rows.Close()
	out := make(map[string]Status, len(ids))
	for rows.Next() {
		var id string
		var st Status
		if err := rows.Scan(&id, &st); err != nil {
			return nil, fmt.Errorf("read status: %w", err)
		}
		out[id] = st
	}
	return out, rows.Err()
}

// Requeue unpublishes a task older than after. The age check in the UPDATE
// keeps two reconcilers from both requeueing it.
func (p *Postgres) Requeue(ctx context.Context, donationID string, after time.Duration) (bool, error) {
	const upd = `
UPDATE outbox SET published_at = NULL
WHERE donation_id = $1 AND published_at < now() - make_interval(secs => $2)`
	tag, err := p.pool.Exec(ctx, upd, donationID, after.Seconds())
	if err != nil {
		return false, fmt.Errorf("requeue: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// ApplyEvent stores the event and applies its status in one transaction, so
// a 500 is safe to retry. A repeated event_id is a no-op.
func (p *Postgres) ApplyEvent(ctx context.Context, ev ProviderEvent) (duplicate, changed bool, err error) {
	from, ok := allowedFrom[ev.Status]
	if !ok || ev.Status == StatusUnknown {
		return false, false, fmt.Errorf("apply event: %q is not a final status", ev.Status)
	}
	const ins = `
INSERT INTO provider_events (event_id, idempotency_key, status, payload)
VALUES ($1, $2, $3, $4::jsonb)
ON CONFLICT (event_id) DO NOTHING`
	const upd = `
UPDATE donations SET status = $2, status_changed_at = now()
WHERE idempotency_key = $1 AND status = ANY($3)`

	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return false, false, fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback(ctx)

	tag, err := tx.Exec(ctx, ins, ev.ID, ev.IdempotencyKey, string(ev.Status), string(ev.Payload))
	if err != nil {
		return false, false, fmt.Errorf("store event: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return true, false, nil // seen before
	}
	moved, err := tx.Exec(ctx, upd, ev.IdempotencyKey, string(ev.Status), from)
	if err != nil {
		return false, false, fmt.Errorf("apply event: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, false, fmt.Errorf("commit: %w", err)
	}
	return false, moved.RowsAffected() == 1, nil
}

// OutboxBacklog is cheap thanks to the partial index on unpublished rows.
func (p *Postgres) OutboxBacklog(ctx context.Context) (int, error) {
	var n int
	if err := p.pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE published_at IS NULL`).Scan(&n); err != nil {
		return 0, fmt.Errorf("outbox backlog: %w", err)
	}
	return n, nil
}
