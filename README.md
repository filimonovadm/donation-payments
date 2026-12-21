# donation-payments

[![CI](https://github.com/filimonovadm/donation-payments/actions/workflows/ci.yml/badge.svg)](https://github.com/filimonovadm/donation-payments/actions/workflows/ci.yml)
[![Chaos](https://github.com/filimonovadm/donation-payments/actions/workflows/chaos.yml/badge.svg)](https://github.com/filimonovadm/donation-payments/actions/workflows/chaos.yml)
[![Zone drain](https://github.com/filimonovadm/donation-payments/actions/workflows/zone-drain.yml/badge.svg)](https://github.com/filimonovadm/donation-payments/actions/workflows/zone-drain.yml)
![Go](https://img.shields.io/github/go-mod/go-version/filimonovadm/donation-payments)
![Kubernetes](https://img.shields.io/badge/Kubernetes-3%20zones-326CE5?logo=kubernetes&logoColor=white)
[![Helm chart](https://img.shields.io/badge/Helm-chart-0F1689?logo=helm&logoColor=white)](deploy/helm/donation-payments)
![NATS JetStream](https://img.shields.io/badge/NATS-JetStream-27AAE1?logo=natsdotio&logoColor=white)
![Postgres](https://img.shields.io/badge/Postgres-17-4169E1?logo=postgresql&logoColor=white)
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](LICENSE)

Payment intake backend for online fundraising. Donors give to non-profits through a widget embedded on the NPO's site,
and the backend must accept every donation exactly once: through traffic peaks, payment provider failures and the loss of a whole availability zone.

I designed this system and built it end to end: API, data model, queueing, failure handling, observability and load testing.

**At a glance**, every number below is produced by a script in this repo and can be re-run:

- **0 double charges, 0 lost donations** in a chaos run: 1,000 donations, 50% provider timeouts, 10% errors, duplicate and late webhooks,
  workers stopped and Postgres down mid-run. Checked against the provider's own records.
- **20× traffic peak** (5 → 100 requests/s): p95 under 4 ms, 0 errors. The peak becomes a queue, not an outage.
- **A whole availability zone drained at the peak** in Kubernetes: 0 failed requests out of ~10,400. Runs in CI on every change to the cluster setup.
- **8 alerts on donations and payments, each unit-tested**: a queue outage fired an alert in 2 minutes while donors noticed nothing.
- **Every safeguard is tested by breaking it**: remove the unique index, the PDB or the signature check, and a test or a check goes red.

**[FAQ](docs/FAQ.md)**: can a donor be charged twice, what happens when the provider times out or the database goes down,
how it survives a peak and a zone loss, and what adopting it with another provider or database takes.

![A chaos run on the Grafana dashboard](docs/images/chaos.gif)

*A chaos run, 400 donations, on the "Chaos run" dashboard. The provider loses half of its answers; workers stop; Postgres goes down
and clients retry with the same key; the queue then drains to zero. All 7 checks pass: no double charge, nothing lost.*

## The problem

Fundraising traffic is spiky: a campaign launch or Giving Tuesday brings 20× the usual load within minutes.
Payment providers time out and send duplicate webhooks, and clients retry. Three failures matter most:

- **Double charge.** A retried request turns into a second payment.
- **Lost payment.** A donation is accepted but never reaches the provider, or the provider charged and we have no record of it.
- **Downtime at the peak.** A deploy, a node or a zone failure drops donations at the moment they matter most.

## How the design handles it

| Risk | Decision | State |
|---|---|---|
| Double charge | `Idempotency-Key` on every request, enforced by a unique index and `INSERT … ON CONFLICT DO NOTHING`. The same key goes to the provider, so every hop is idempotent. | done |
| Task lost between DB and queue | Transactional outbox: the donation and its task commit together; a relay publishes at-least-once and JetStream drops duplicates by message ID. | done |
| Provider down or slow | Retries with exponential backoff and jitter; a circuit breaker stops calls and pauses the queue consumer while the provider is down. | done |
| Provider timeout: charged or not? | `unknown` is a first-class status. No blind retry: the answer comes from the provider's webhook or from reconciliation. | done |
| Duplicate or forged webhooks | HMAC-SHA256 signature with a timestamp, idempotency by `event_id`; the event is stored and applied in one transaction. | done |
| Anything the normal path missed | Reconciliation every minute asks the provider about `unknown` and stuck `pending` donations and settles or requeues them. | done |
| Peaks | The API only writes to Postgres; the queue absorbs the peak and workers scale out. Load-tested at 20×. | done |
| Deploys | Readiness goes red and traffic drains before shutdown; workers hand unfinished tasks back to the queue. | done |
| Zone loss | Kubernetes across 3 zones: one API and one worker per zone, PDB, HPA, `preStop` before shutdown. A zone drained at the peak: 0 failed requests. | done (kind) |
| Secrets | None in git or the Helm chart: in Kubernetes they come from Vault through External Secrets Operator. | done (kind) |

**Scope.** The payment provider and the zones are emulated (a mock provider with configurable faults; a kind cluster whose
three nodes are labelled as zones), so the whole system, including failure injection, runs on one machine. Only the application
runs in Kubernetes; Postgres, NATS, the provider, Vault, Prometheus and Grafana run outside the cluster as single containers,
standing in for a company's managed services (a multi-zone database, a 3-node JetStream cluster). No real payments or card data are processed.
The mock provider behaves like a real one where it matters: it honours idempotency keys, keeps its charges across restarts,
charges and then loses the answer, and sends signed webhooks late and twice. The charge is made server-side, as for a recurring
donation on a saved card; a first card payment would also need the donor to confirm it with the bank (3-D Secure) on the
provider's page, after which the same asynchronous path applies.

**[Deploying it](docs/deployment.md)**: what runs where, the Helm chart, secrets from Vault, metrics, and what changes in a company.

## Architecture

A request reaches the API through the node's port (`NodePort`, on `localhost:8080` in the sandbox) and the `api` Service,
which balances over the ready API pods, one per zone: a pod that is not ready or is leaving its node gets no traffic.
In a company a load balancer and an Ingress or Gateway API controller sit in front of the same Service
([Deploying it](docs/deployment.md#in-a-company)). A global load balancer across regions is not built.

```mermaid
flowchart LR
    donor(["Donor<br/>widget on an NPO site"])
    port["localhost:8080<br/>kind port mapping"]

    subgraph k8s ["Kubernetes cluster · 3 zones"]
        np["NodePort 30080<br/>kube-proxy"]
        svc["Service api<br/>ready pods only"]
        api["donation-api × 3<br/>Idempotency-Key<br/>outbox relay<br/>webhooks: HMAC"]
        worker["payment-worker × 3<br/>retries · breaker<br/>reconciliation"]
    end

    subgraph out ["Outside the cluster"]
        db[("Postgres")]
        q[["NATS JetStream"]]
    end

    psp["Payment provider<br/>mock with faults"]

    donor --> port --> np --> svc --> api
    api -->|donation + task| db
    api -->|publish task| q
    q -->|deliver| worker
    worker -->|status| db
    worker -->|charge| psp
    psp -.->|signed webhooks| np

    classDef done fill:#d3f9d8,stroke:#2b8a3e,color:#1b4332
    classDef ext fill:#e7f5ff,stroke:#1971c2,color:#0b3d6b
    class np,svc,api,worker,db,q done
    class donor,psp,port ext
```

### Life of one donation

```mermaid
sequenceDiagram
    autonumber
    participant D as Donor's widget
    participant A as Donation API
    participant DB as Database
    participant Q as Queue
    participant W as Payment worker
    participant P as Payment provider

    D->>A: donate 25 USD, with a unique request key
    A->>DB: save the donation "in progress" and its payment task, together
    A-->>D: accepted, status "in progress"
    D->>A: every 2 s: what is the status?
    A->>DB: read the status
    A-->>D: still "in progress"
    A->>Q: pass the payment task on
    Q->>W: next task
    W->>P: charge the card, with the same request key
    P-->>W: paid, or declined by the bank
    W->>DB: write the result: "succeeded" or "failed"
    D->>A: 2 s later: what is the status?
    A->>DB: read the status
    A-->>D: "succeeded": thank you · "failed": declined by the bank
```

The answer at step 3 means "accepted", not "paid". The worker does not report back to the API: it writes the result to the
database (step 11), and the widget, which asks every couple of seconds from step 3 on, finds it there on its next question
(steps 12–14), shows it and stops asking. A bank decline is final.

**When something goes wrong:**

| What goes wrong | What the system does | What the donor sees |
|---|---|---|
| The widget sends step 1 again (lost answer, double click) | The same request key returns the same donation; nothing new is saved | the same donation, charged once |
| The provider is unavailable at step 9 (error, no connection) | The worker tries again later, with growing pauses. After 5 failures in a row it stops taking tasks for 30 s (circuit breaker): they wait in the queue instead of failing | "in progress" a little longer |
| No answer at step 10 in time: the card may or may not be charged | The status becomes "unknown" and the card is **not** charged again. The provider's notification (webhook) or the check below gives the result | "in progress", then the result |
| The provider sends its notification (webhook), maybe late or twice | The API checks its signature, stores it once by event ID and sets the status; a second copy changes nothing | the result |
| A task is lost or runs out of retries | Every minute a check (reconciliation) asks the provider about unknown and stuck donations, then sets the status or sends the task again | the result, later |
| The worker and a webhook report at the same time | The status is checked and changed in one database step, so the first final answer wins | one result |

Status changes follow fixed rules (`pending → succeeded | failed | unknown`, `unknown → succeeded | failed`) and are checked
inside the `UPDATE` itself, so the worker, a webhook and reconciliation can race without overwriting a final status.

## Results

### Chaos check: 1000 donations under failures

[`chaos.py`](sandbox/checks/chaos.py) sends 1000 donations over a minute to a stack set up to fail, then checks the result
against the provider's own records.

| Fault injected | |
|---|---|
| Provider charges, then holds the answer past our timeout | 50% |
| Provider answers 503 before charging | 10% |
| Card declined | 5% |
| Webhook sent twice / sent 2 s late | 30% / all |
| Clients repeat a request with the same key | 10% |
| Workers stopped | for 15 s, mid-run |
| Postgres stopped | for 10 s, mid-run |

| Check | Result |
|---|---|
| Every idempotency key is exactly one donation; repeats got the same donation | pass |
| No donation left `pending` or `unknown`; outbox empty | pass |
| Every `succeeded` donation has a succeeded charge at the provider | pass |
| No `failed` donation was charged; no charge without a donation | pass |

Numbers from one run: 953 succeeded and 47 declined; client retries while Postgres was down were all answered with the original donation;
1,284 webhooks delivered, 284 duplicates dropped by `event_id`, those that hit the database outage delivered again;
everything settled within about 6 minutes.

The check was itself tested on a broken worker (one that treats a timeout as a decline). At first it passed, because the webhook
always arrived before the worker's timeout; delaying webhooks made it fail as it should.
It also found a design flaw: a worker with an open circuit breaker kept taking tasks and failing them, which burned retry attempts.
Pausing the consumer while the breaker is open cut retries from 8,086 to 361 in the same scenario.

![Business view of a chaos run](docs/images/grafana-chaos.png)

*The business dashboard after a shorter run (400 donations, same faults). The counts at the top come straight from the database:
every donation ended succeeded or declined, none is still in progress. While Postgres was down, requests got a "try again" (503)
within 3 seconds (orange; bottom panel) and the widget retried with the same key, so no donor was charged twice. Lost provider
answers show in the payment result time: those donations waited for a late webhook or reconciliation.*

### Load: a 20× peak

[`donations.js`](sandbox/checks/load/donations.js) (k6): 5 requests/s, then 100 requests/s for a minute; 10% of requests are repeated with the same key.

| | 1 worker | 3 workers (default) |
|---|---|---|
| Requests | 10,395 | 10,394 |
| p95 of `POST /donations` | 3.8 ms | 2.7 ms |
| Failed requests / replay mismatches | 0 / 0 | 0 / 0 |
| Tasks waiting at the top of the peak | ~7,000 | ~3,100 |
| Time to drain the queue after the peak | ~6.5 min | ~1 min |
| Time to the payment result, p95: at the base rate / over the whole run | 0.5 s / 6 min | 0.5 s / 58 s |

The API takes the peak at a steady few milliseconds because it only writes the donation and its outbox row;
the peak turns into a queue, not into errors. Donors pay for it in waiting: at the base rate the result comes in half a second,
while during the peak a donation waits for the payments queued ahead of it, up to a minute with three workers. The worker is the bottleneck (about 18 donations/s per replica with a 50 ms provider)
and scales out with no code change. It should scale on queue lag, not CPU: it spends its time waiting for the provider.
All numbers come from one laptop and a mock provider: they show where the limits are and how the system scales, not production capacity.

![Business view of the 20x peak](docs/images/grafana-load.png)

*The 20× peak with one worker. Every donation is accepted in about 5 ms throughout. Payments pile up while the
peak lasts (~7,000 in progress) and one worker clears them at a steady ~18 per second, so the last donors wait about
6 minutes for the result; every one of the 9,449 succeeded.*

### Zone loss: drain a zone at the peak

[`zone-drain.sh`](sandbox/checks/zone-drain.sh) runs the same k6 peak inside the cluster and runs `kubectl drain`
on the zone-a node on the way up to 100 requests/s. Its API pod and worker pod are evicted and rescheduled into zone-b and zone-c.

| | Result |
|---|---|
| Requests during the run | 10,394 |
| Failed requests | 0 |
| p95 of `POST /donations` | 2.4–12.6 ms over several runs |
| Donations stored / requests that create one | 9,449 / 9,449 |
| Left `pending` or `unknown` after the run | 0 |

What makes it work: three API replicas, one per zone (`topologySpreadConstraints`); a PDB that keeps at least two
available, so a drain evicts one at a time; readiness on `/readyz` and a 5 s `preStop` sleep, so a pod leaves the Service
before it stops taking requests; and the worker hands unfinished tasks back to the queue on SIGTERM.
The check was run against a broken setup too: one API replica pinned to zone-a and no PDB gave 64.5% failed requests.

## Operations: knowing before donors do

For a fundraising platform the cost of a problem is counted in donations: a payment path quietly stuck through a campaign
evening loses money and trust. So monitoring is about donations and payments, not CPU or disk.

An agent in the cluster scrapes the API and the workers and sends the metrics to the central Prometheus outside it.
The SLI is the share of donations that succeeded (`donation_status_changes_total{status, source}`); `source` shows what settled
each one: the worker, a webhook or reconciliation. Grafana comes up with three dashboards:

| Dashboard | For | Shows |
|---|---|---|
| **Donations: business view** (home) | a fundraising or product team | donations received, succeeded, declined, still in progress (exact counts from the database); time to accept and time to the payment result |
| **Chaos run** | anyone watching a failure | are donations accepted, how much work waits, who settles donations, what the provider did |
| **Donations** | engineers on call | queue lag, outbox, provider calls and latency, circuit breakers, API errors and p95 by route, retries, webhooks |

**What the service promises:**

| Promise to donors and the NPO | Target | How it is measured |
|---|---|---|
| A donation is accepted quickly | 95% of requests under 300 ms | `http_request_duration_seconds`; k6 fails the run above it |
| The donor learns the result soon | 95% within seconds at normal traffic; during a 20× peak, as long as the queue takes to drain (~1 min with 3 workers) | time from acceptance to `succeeded`/`failed` in the database (business dashboard) |
| A donation is accepted | under 1% of requests fail | `http_requests_total` by code; k6 threshold |
| A charged donation is never lost or charged twice | 0, always | chaos check against the provider's records, in CI weekly |
| Every donation gets a final answer | nothing in progress for long | `queue_pending_tasks`, `outbox_backlog`, reconciliation |

**Alerts** ([`alerts.yml`](sandbox/infra/monitoring/alerts.yml)): `page` means money is at risk now, `ticket` means look today, nothing is lost yet.

| Alert | What it means in plain words | Level |
|---|---|---|
| `DonationSuccessRateLow` | fewer than 90% of donations succeed (not raised on a quiet night with a handful) | page |
| `OutboxNotPublishing` | donations are accepted but payments do not start (queue down) | page |
| `PaymentQueueNotDraining` | over 1,000 payments have waited for 15 minutes; a peak that clears does not count | page |
| `NoPaymentWorkers` | nothing is processing payments | page |
| `DonationAPIErrors` | over 5% of donation requests fail | page |
| `PaymentProviderUnavailable` | the provider has been down for 10 minutes | page |
| `PaymentRetriesExhausted` | a payment ran out of retries; reconciliation will settle it | ticket |
| `ReconciliationSettlingTooMuch` | the safety net settles over 10% of donations: something goes missing | ticket |

Each alert links to its **[runbook](docs/runbooks.md)** and has unit tests ([`alerts_test.yml`](sandbox/infra/monitoring/alerts_test.yml),
`promtool`, in CI): it fires on its problem and stays quiet on the normal situation that looks like it, such as a peak that drains.

![An alert firing while the message queue is down](docs/images/alert-firing.png)

*NATS stopped for four minutes. The API kept accepting donations into the outbox, `OutboxNotPublishing` fired after two minutes,
and when NATS came back the waiting donations were paid within seconds. This drill found two real bugs, both fixed: the NATS client
gave up reconnecting for good after two minutes, and the backlog gauge read 0 exactly while tasks piled up.*

**[Postmortems](docs/postmortems.md)**: six problems the checks found, written up as incidents: cause, fix, lessons.

## Run

**In the browser, nothing to install:**

[![Open in GitHub Codespaces](https://github.com/codespaces/badge.svg)](https://codespaces.new/filimonovadm/donation-payments)

The codespace brings up the cluster and the services next to it (about 10 minutes on the default 2-core machine) and opens Grafana. Open the **Chaos run** dashboard, then in
the terminal run `python3 sandbox/checks/chaos.py -n 300` and watch donations survive a lost provider, stopped workers and a database
outage; the script ends with its 7 checks. A codespace uses the free monthly Codespaces quota of whoever opens it.

**Locally** (needs Docker, [kind](https://kind.sigs.k8s.io), kubectl and Helm):

```bash
sandbox/up.sh      # the kind cluster with the app; Postgres, NATS, provider, Vault, Prometheus, Grafana next to it
curl -i -X POST localhost:8080/donations \
  -H 'Idempotency-Key: donation-1' -H 'Content-Type: application/json' \
  -d '{"amount_minor":2500,"currency":"USD","campaign_id":"giving-tuesday"}'
```

Send the same command twice: the second answer is `200` with the same `id`. Then `GET localhost:8080/donations/<id>` shows it `succeeded`.

| Service | Address |
|---|---|
| API | http://localhost:8080 |
| Grafana (business view on the home page, no login to view) | http://localhost:3000 |
| Prometheus | http://localhost:9090 |
| Vault (token: `VAULT_ROOT_TOKEN` in the generated `sandbox/infra/.env`) | http://localhost:8200 |
| Mock provider | http://localhost:8091 (`GET /charges` lists every charge) |

```bash
python3 sandbox/checks/chaos.py                                         # the chaos check (~8 min)
sandbox/checks/zone-drain.sh                                            # drain zone-a under the 20x peak (~5 min)
docker compose -f sandbox/infra/compose.yaml --profile load run --rm k6 # the load test (~3 min)
sandbox/app/up.sh                                                       # after a code change: new image, helm upgrade
kind delete cluster --name donations && docker compose -f sandbox/infra/compose.yaml down   # stop it all
```

What runs where and why: [Deploying it](docs/deployment.md).

## Test

```bash
go test ./...                       # unit tests, no infrastructure needed
set -a; source sandbox/infra/.env; set +a   # the passwords sandbox/up.sh made
TEST_DATABASE_URL="postgres://donation:$DB_PASSWORD@localhost:5433/donation?sslmode=disable" \
TEST_NATS_URL=nats://localhost:4222 \
  go test ./... -race -count=1      # plus integration tests against real Postgres and NATS
```

Integration tests run in their own database (`donation_test`, recreated with all migrations on every run) and their own stream,
so they can run next to the live system. The key tests were checked against deliberately broken code: remove the protection,
the test fails.

**CI** ([`.github/workflows`](.github/workflows)), all results public in the Actions tab:

| Workflow | When | What |
|---|---|---|
| CI | every push and pull request | gofmt, `go vet`, `govulncheck`, all tests with `-race` against real Postgres and NATS, alert rule tests (`promtool`), Helm chart lint and render, image build, `trivy` image scan |
| Chaos | payment path changes, weekly, on demand | the whole system and `chaos.py` with 1,000 donations |
| Zone drain | Kubernetes setup changes, on demand | the whole system, zone-a drained at the 20× peak |

A run with skipped tests fails: integration tests skip themselves without a database, and a green run that tested nothing
is worse than a red one. `govulncheck` fails only on vulnerabilities our code can reach; on its first run it found 15 in the
Go standard library and `trivy` found one in a NATS dependency, fixed by updating Go and the module. Actions are pinned to commit SHAs.

## Trade-offs

- **Exactly-once is built, not given.** Delivery is at-least-once at every hop; duplicates are absorbed by the unique index,
  JetStream's 2-minute dedup window, the provider's idempotency key and the webhook `event_id`.
- **`unknown` waits instead of retrying.** A retry with the same key would be safe at a well-behaved provider, but the rule here is
  to ask, not guess. Reconciliation waits 5 minutes before asking, so a charge still in progress is not read as "no charge".
- **The relay lives inside the API.** Less to deploy and it scales with the API; `FOR UPDATE SKIP LOCKED` keeps replicas apart.
  Under heavy load it shares CPU with request handling.
- **The circuit breaker is per worker replica.** A shared breaker would need Redis or a service mesh (outlier detection).
  "5 failures in a row" is crude: with 50% timeouts it opens often; a failure-rate window would be smoother.
- **Migrations run on the first start of an empty volume.** On an existing volume new files in `migrations/` are applied by hand
  (`docker exec -i donations-postgres psql -U donation -d donation < migrations/00N_*.sql`). A real deployment needs a migration tool.
- **The API's HPA scales on CPU.** It is enough for a handler that only writes to Postgres; the worker should scale on
  queue lag, which needs KEDA or a custom metrics adapter and is not set up here.
- **Single containers stand in for managed services.** Postgres, NATS and Vault (dev mode, in memory) outside the cluster are one
  instance each; their availability is what a company's managed services provide.

## Layout

At the root is the product; everything that stands in for a company on one machine is in `sandbox/`.

| Path | What |
|---|---|
| `cmd/`, `internal/`, `migrations/`, `Dockerfile` | the application: API, worker, mock provider; packages for the store, queue, payments, webhooks, metrics |
| `deploy/helm/donation-payments` | the Helm chart: API, workers, PDB, HPA, zone spread, secrets through External Secrets |
| `sandbox/cluster` | the 3-zone kind cluster and the platform pieces in it: External Secrets Operator, Vault login, Prometheus agent |
| `sandbox/infra` | the services outside the cluster; `monitoring/` holds alert rules with tests and Grafana dashboards |
| `sandbox/app` | builds the image and installs the chart into the cluster |
| `sandbox/checks` | chaos check, k6 load test, zone drain |
| `docs/` | deployment, runbooks, postmortems, FAQ |

## Next

- Scale the worker on queue lag (KEDA on JetStream consumer pending) instead of a fixed replica count.
- Two regions behind a health-checked load balancer, with failover.

## License

[MIT](LICENSE)
