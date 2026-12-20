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
	// Rollback после Commit ничего не делает, поэтому его можно звать всегда.
	defer tx.Rollback(ctx)

	d, err := scan(tx.QueryRow(ctx, insert, key, hash, n.AmountMinor, n.Currency, n.CampaignID))
	if errors.Is(err, pgx.ErrNoRows) {
		// Ключ уже занят: в этой транзакции писать нечего. Закрываем её сразу,
		// чтобы не держать два соединения, и читаем существующую запись.
		tx.Rollback(ctx)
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

// findByKey возвращает донат, ранее созданный с этим ключом. Если тот запрос
// был с другим телом, это не повтор, а попытка оплатить другое: ErrKeyReuse.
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
	if errors.As(err, &pgErr) && pgErr.Code == "22P02" { // неверный формат uuid
		return Donation{}, ErrNotFound
	}
	if err != nil {
		return Donation{}, fmt.Errorf("get: %w", err)
	}
	return d, nil
}

// scan reads the columns listed in cols. Columns selected after them
// go into extra, in order.
// allowedFrom lists, for each result status, the statuses a donation may
// move from. succeeded and failed are final: nothing moves out of them.
var allowedFrom = map[Status][]string{
	StatusSucceeded: {string(StatusPending), string(StatusUnknown)},
	StatusFailed:    {string(StatusPending), string(StatusUnknown)},
	StatusUnknown:   {string(StatusPending)},
}

// SetStatus moves the donation to status to, if its current status allows
// it, and reports whether it did. The check and the change are one UPDATE,
// so when two writers race (the worker and a webhook), only one wins and
// a final status is never overwritten. false is not an error: for example,
// a task delivered again for a donation that already succeeded.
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

func scan(row pgx.Row, extra ...any) (Donation, error) {
	var d Donation
	var status string
	dest := []any{&d.ID, &d.AmountMinor, &d.Currency, &d.CampaignID, &status, &d.CreatedAt}
	err := row.Scan(append(dest, extra...)...)
	d.Status = Status(status)
	return d, err
}

// OutboxItem is one task waiting to be published to the queue.
type OutboxItem struct {
	ID             int64
	DonationID     string
	IdempotencyKey string
}

// PublishOutbox takes up to limit unpublished outbox rows, calls publish for
// each one and marks it published. It returns how many rows were published.
//
// FOR UPDATE SKIP LOCKED: the rows stay locked until commit, and a second
// relay (another API replica) skips them instead of waiting. So two replicas
// do not publish the same row at the same time.
//
// If publish fails, we stop: rows marked so far are committed, the failed
// row and the rest stay unpublished and are picked up on the next call.
// If the process dies after publish but before commit, the row is published
// again later; the queue drops the duplicate by idempotency key.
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
	// CollectRows reads every row into OutboxItem (columns in field order)
	// and closes rows, so the connection is free for the UPDATEs below.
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

// Stuck is a donation whose outcome the reconciler checks at the provider.
type Stuck struct {
	ID             string
	IdempotencyKey string
	Status         Status
}

// ListStuck returns up to limit donations, oldest first, that need a check
// at the provider:
//   - unknown for longer than unknownAfter. The grace period matters: a
//     charge still in progress at the provider must not read as "none";
//   - pending, with the task published longer than pendingAfter ago: its
//     retries are over or the task was lost.
//
// A pending donation whose task still waits in the outbox (published_at is
// NULL) is not stuck: the relay will send it.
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

// Requeue puts the donation's task back for the relay to publish again, if
// it was published longer than after ago, and reports whether it did.
// The age check is part of the UPDATE: two reconcilers cannot both requeue
// it, and a task just requeued is not requeued again until it is old.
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

// ApplyEvent stores the event and applies its status in one transaction:
// either both happen or neither, so an error is safe to answer with a 500
// and let the provider send the event again.
//
// ON CONFLICT DO NOTHING on event_id makes a repeated event a no-op, even
// when two copies arrive at once: the second INSERT waits for the first
// transaction and then inserts nothing. The status change uses the same
// rules as SetStatus, so a final status is never overwritten.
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

// OutboxBacklog counts tasks not yet published. The partial index on
// unpublished rows keeps this cheap.
func (p *Postgres) OutboxBacklog(ctx context.Context) (int, error) {
	var n int
	if err := p.pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE published_at IS NULL`).Scan(&n); err != nil {
		return 0, fmt.Errorf("outbox backlog: %w", err)
	}
	return n, nil
}
