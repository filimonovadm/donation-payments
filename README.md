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

Most payment providers are idempotent on their side. The mistakes that charge a donor twice or lose a payment are made on
the company's side of the integration: in its own API, database, queue, worker and webhook handler. This repository is a
worked example of that side for online fundraising, where donors give to non-profits through a widget on the NPO's site,
together with the evidence that it holds up under failure.

The provider and the availability zones are emulated (a mock provider with configurable faults, a kind cluster with three
nodes labelled as zones), so everything runs on one machine and no real payments are made. The Helm chart, the alert rules
and the dashboards are what a company would deploy. Questions a team asks before adopting it are answered in the [FAQ](docs/FAQ.md).

## Mistakes it prevents

Each row is a mistake that is easy to make on the company's side, what it cost in a test run, and how this repository
avoids it. The costs come from chaos runs of 1,000 donations with half of the provider's answers lost, run once as is and once
with the mistake put back in ([Results](docs/results.md)).

| The mistake | What it cost | How it is avoided here |
|---|---|---|
| A repeated request (a double click, a retry after a network error) is treated as a new donation | 79 of 1,000 donors charged twice | One donation per `Idempotency-Key`, enforced by a unique index in the database |
| A retry or a status check reaches the provider under a new idempotency key | 461 donors who paid were shown as declined | The donor's key goes with every call to the provider, so a retry or a check finds the same charge |
| Nobody listens to the provider's webhooks or checks its records | 484 donors who paid were never shown as paid; 506 donations stuck | Signed webhooks, each applied once, and a reconciliation pass every minute |
| The donation is saved, then the service crashes before the payment is queued | the donation is accepted and never charged | The donation and its payment task are saved in one transaction (outbox); [tested](internal/donation/postgres_test.go) |
| Every worker keeps calling a provider that is down | 8,086 retries in one run instead of 361 | Retries with growing pauses; workers stop taking tasks while the provider is down |
| A deploy or a lost zone takes requests down | 64.5% of requests failed with one API replica and no PDB | One pod per zone, at least two kept running, graceful shutdown |

With the first three mistakes and a blind retry of timeouts together, 383 of 1,000 donors were charged more than once.
Each donor gave a random amount from €1 to €100, €49,647 in all; the 780 extra charges took another €37,983 from them. With this design no donor was charged twice and none was left without a result.
Half of the answers lost is far more than a real provider loses, but each lost answer costs the same. A blind retry with the
same key did no harm against this mock provider; [Results](docs/results.md#without-the-safeguards) explains why the
`unknown` status still matters with a real one.

![A chaos run on the business dashboard](docs/images/chaos.gif)

*The run of this design on the business dashboard: the banner says what is broken at the moment, the counts come from the
database. The last frame compares it with the queue-only version.*

## Architecture

What runs where in production. Only the application lives in Kubernetes: the API and the payment workers from this
repository's Helm chart, one pod of each in every availability zone, so losing a zone costs a third of the capacity, not the
service. Everything that keeps state (the database, the queue, the secret store, monitoring) is a managed service of the
company outside the cluster. How a donation travels through these parts is shown in the next diagram.

![Architecture: what runs in Kubernetes and what runs outside it](docs/images/architecture.png)

On one machine the same layout runs as a [sandbox](docs/deployment.md): a 3-node kind cluster with zone labels, a NodePort
instead of the load balancer, and single containers instead of the managed services. The diagram's source is
[`architecture.excalidraw`](docs/images/architecture.excalidraw) (open it at excalidraw.com).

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

What happens when a step fails: [How the payment path handles failures](docs/how-it-works.md).

## Operations

Monitoring follows donations rather than machines. The main signal is the share of donations that succeed, and each status
change records what settled it: the worker, a webhook or reconciliation. Grafana has a business view for the fundraising
team, a dashboard for the engineer on call and one for watching a failure. Eight alerts page when money is at risk; each
has unit tests and a runbook, and a queue outage fired one in two minutes while donations kept being accepted. Problems the
checks found are written up as postmortems.

More: [Operations](docs/operations.md) (dashboards, SLOs, alerts), [Runbooks](docs/runbooks.md),
[Postmortems](docs/postmortems.md), [Deploying it](docs/deployment.md) (Helm, secrets from Vault, managed services).

## Try it

**In the browser, nothing to install:**

[![Open in GitHub Codespaces](https://github.com/codespaces/badge.svg)](https://codespaces.new/filimonovadm/donation-payments)

1. Open the codespace and wait about 10 minutes: it brings up the cluster and the services next to it, then opens Grafana.
2. In Grafana open the **Chaos run** dashboard.
3. In the terminal run `python3 sandbox/checks/chaos.py -n 300`.
4. Watch donations survive a lost provider, stopped workers and a database outage; the script ends with its 7 checks.

The default 2-core codespace is enough for this check; the load test and the zone drain need a bigger machine.
A codespace uses the free monthly Codespaces quota of whoever opens it.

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

## Test

```bash
go test ./...                       # unit tests, no infrastructure needed
set -a; source sandbox/infra/.env; set +a   # the passwords sandbox/up.sh made
TEST_DATABASE_URL="postgres://donation:$DB_PASSWORD@localhost:5433/donation?sslmode=disable" \
TEST_NATS_URL=nats://localhost:4222 \
  go test ./... -race -count=1      # plus integration tests against real Postgres and NATS
```

The key tests were checked against deliberately broken code: remove the protection, the test fails.
CI runs on every push: gofmt, `go vet`, `govulncheck`, all tests with `-race` against real Postgres and NATS (a run with skipped
tests fails), alert rule tests, Helm lint, image build and `trivy` scan. The chaos check runs weekly and the zone drain on
every change to the Kubernetes setup; all results are public in the [Actions](https://github.com/filimonovadm/donation-payments/actions) tab.

## Trade-offs

- Delivery is at-least-once at every hop, so exactly-once comes from removing duplicates: the unique index, JetStream's
  2-minute dedup window, the provider's idempotency key and the webhook `event_id`.
- A timeout becomes `unknown` and is not retried. A retry with the same key would be safe at a well-behaved provider, but
  the system asks the provider instead. Reconciliation waits 5 minutes before asking, so a charge still in progress is not read as "no charge".
- The relay lives inside the API. Less to deploy and it scales with the API; `FOR UPDATE SKIP LOCKED` keeps replicas apart.
  Under heavy load it shares CPU with request handling.
- The circuit breaker is per worker replica. A shared breaker would need Redis or a service mesh (outlier detection).
  "5 failures in a row" is crude: with 50% timeouts it opens often; a failure-rate window would be smoother.
- Migrations run on the first start of an empty volume. On an existing volume new files in `migrations/` are applied by hand
  (`docker exec -i donations-postgres psql -U donation -d donation < migrations/00N_*.sql`). A real deployment needs a migration tool.

## Layout

At the root is the product; everything that stands in for a company on one machine is in `sandbox/`.

| Path | What |
|---|---|
| `cmd/`, `internal/`, `migrations/`, `Dockerfile` | the application: API, worker, mock provider; packages for the store, queue, payments, webhooks, metrics |
| `deploy/helm/donation-payments` | the Helm chart: API, workers, PDB, HPA, zone spread, secrets through External Secrets |
| `sandbox/cluster` | the 3-zone kind cluster and the platform pieces in it: External Secrets Operator, Vault login, Prometheus agent |
| `sandbox/infra` | the services outside the cluster; `monitoring/` holds alert rules with tests and Grafana dashboards |
| `sandbox/app` | builds the image and installs the chart into the cluster |
| `sandbox/checks` | chaos check, the same check with each safeguard switched off, k6 load test, zone drain |
| `docs/` | how it works, results, operations, deployment, runbooks, postmortems, FAQ |

## Next

- Scale the worker on queue lag (KEDA on JetStream consumer pending) instead of a fixed replica count.
- Two regions behind a health-checked load balancer, with failover.

## License

[MIT](LICENSE)
