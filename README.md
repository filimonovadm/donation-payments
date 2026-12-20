# donation-payments

Payment intake backend for online fundraising. Donors give to non-profits through a widget embedded on the NPO's site,
and the backend must accept every donation exactly once: through traffic peaks, payment provider failures and the loss of a whole availability zone.

I designed this system and am building it end to end: API, data model, queueing, failure handling and the infrastructure around it.

## The problem

Fundraising traffic is spiky: a campaign launch or Giving Tuesday brings 20× the usual load within minutes.
Payment providers time out and send duplicate webhooks, and clients retry. Three failures matter most:

- **Double charge.** A retried request turns into a second payment.
- **Lost payment.** A donation is accepted but never reaches the provider, or the provider charged and we have no record of it.
- **Downtime at the peak.** A deploy, a node or a zone failure drops donations at the moment they matter most.

## How the design handles it

| Risk | Decision | State |
|---|---|---|
| Double charge | `Idempotency-Key` on every request, enforced by a unique index and `INSERT … ON CONFLICT DO NOTHING`. Verified with 50 concurrent requests against real Postgres. | done |
| Task lost between DB and queue | Transactional outbox: the donation and its task commit together; a relay publishes at-least-once and JetStream drops duplicates by message ID. | in progress |
| Provider timeouts | `unknown` is a first-class status: no blind retries, the worker and reconciliation ask the provider. | planned |
| Duplicate webhooks | HMAC signature check, idempotency by `event_id`, store first and process second. | planned |
| Peaks, deploys, zone loss | Stateless API, the queue absorbs load, readiness drains traffic before shutdown; Kubernetes across 3 zones with PDB, HPA and topology spread. | partly done |

**Scope.** The payment provider, regions and zones are emulated (mock provider, Docker Compose, kind), so the whole system,
including failure injection, runs on one machine. No real payments or card data are processed.

## Architecture

Target design. Green boxes and solid arrows are implemented; grey dashed ones are planned.

```mermaid
flowchart LR
    donor(["Donor<br/>widget on an NPO site"])

    subgraph edge ["Edge"]
        cdn["CDN<br/>widget JS, static"]
        lb["Global LB / GeoDNS<br/>health checks"]
    end

    subgraph region ["Region · Kubernetes · 3 zones"]
        api["donation-api<br/>Idempotency-Key"]
        db[("Postgres<br/>unique index on key")]
        q[["NATS JetStream<br/>job queue"]]
        worker["payment-worker<br/>retries · circuit breaker"]
        wh["webhook endpoint<br/>HMAC · event_id"]
        rec["reconciliation<br/>every N minutes"]
    end

    psp["Mock payment provider<br/>timeouts · 5xx · duplicate webhooks"]
    obs["Prometheus + Grafana<br/>SLI: successful donations"]

    donor -.-> cdn
    donor -.-> lb -.-> api
    api --> db
    api -.-> q -.-> worker -.-> psp
    worker -.-> db
    psp -.->|webhook| wh -.-> db
    rec -.-> psp
    rec -.-> db
    api -.->|metrics| obs
    worker -.->|metrics| obs

    classDef done fill:#d3f9d8,stroke:#2b8a3e,color:#1b4332
    classDef planned fill:#f1f3f5,stroke:#868e96,stroke-dasharray:5 5,color:#495057
    classDef ext fill:#e7f5ff,stroke:#1971c2,color:#0b3d6b
    class api,db done
    class cdn,lb,q,worker,wh,rec,obs planned
    class donor,psp ext
```

### Life of one donation

```mermaid
sequenceDiagram
    autonumber
    participant D as Donor widget
    participant A as donation-api
    participant DB as Postgres
    participant Q as Queue
    participant W as payment-worker
    participant P as Payment provider

    D->>A: POST /donations + Idempotency-Key
    A->>DB: INSERT ... ON CONFLICT DO NOTHING
    alt new key
        DB-->>A: row created, status pending
        A->>Q: publish job (message id = key)
        A-->>D: 201 Created
    else same key, same body
        DB-->>A: existing row
        A-->>D: 200 OK + Idempotent-Replayed
    else same key, different body
        A-->>D: 422 Unprocessable Entity
    end

    Note over Q,P: planned from step 2
    Q->>W: deliver job (at-least-once)
    W->>P: charge with the same idempotency key
    alt provider answers
        P-->>W: succeeded / failed
        W->>DB: update status
    else timeout
        W->>DB: status unknown, no blind retry
    end
    P-)A: signed webhook with event_id
    A->>DB: store event, update status idempotently
```

## Status

| Part | State |
|---|---|
| Intake API, idempotency, health probes, graceful shutdown | done |
| NATS JetStream, transactional outbox | in progress |
| Payment worker, mock provider | planned |
| Webhooks, reconciliation, chaos test | planned |
| Metrics, dashboards, k6 load test | planned |
| Kubernetes in kind with 3 emulated zones | planned |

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
