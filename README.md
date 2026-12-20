# donation-backend

Regions, availability zones and the payment provider are emulated.

## Step 1: intake API with idempotency

- `POST /donations` requires an `Idempotency-Key` header.
  - first request: `201 Created`
  - same key and same body: `200 OK` with the original donation and `Idempotent-Replayed: true`
  - same key and different body: `422`
- `GET /donations/{id}`
- `GET /healthz` (liveness), `GET /readyz` (readiness; `503` while shutting down or when the database is unreachable)
- Graceful shutdown on `SIGTERM`: readiness goes red first, then in-flight requests finish.

Double-charge protection is a unique index on `idempotency_key` plus `INSERT ... ON CONFLICT DO NOTHING`
(see `migrations/001_init.sql` and `internal/donation/postgres.go`).

## Run

```bash
docker compose up --build
curl -i -X POST localhost:8080/donations \
  -H 'Idempotency-Key: demo-1' -H 'Content-Type: application/json' \
  -d '{"amount_minor":2500,"currency":"USD","campaign_id":"giving-tuesday"}'
```

Send the same command twice: the second answer is `200` with the same `id`.

## Test

```bash
go test ./...                       # unit tests, no database needed
docker compose up -d postgres
TEST_DATABASE_URL='postgres://donation:donation-dev@localhost:5433/donation?sslmode=disable' go test ./... -race -count=1
```

Migrations are applied by the Postgres container on first start only (`docker-entrypoint-initdb.d`).
To re-apply after a change: `docker compose down -v`.
