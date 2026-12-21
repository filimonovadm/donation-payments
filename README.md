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

Payment providers such as Stripe are idempotent on their side. Double charges and lost payments come from your own side
of the integration: the API, the database, the queue, the worker and the webhook handler that every company writes itself.
This repository designs that side and proves it under failure: no donation lost, no donor charged twice.
Every number below comes from a script in this repo and can be re-run; details are in **[Results](docs/results.md)**.

**Same failures, with and without the safeguards.** 1,000 donations while the provider loses half of its answers, fails
1 call in 10 and sends webhooks twice, workers stop and the database goes down. Every version has the same queue and retries;
each row switches safeguards off ([how, and what each row means](docs/results.md#without-the-safeguards)).

| Switched off | Donors charged more than once | Paid, but shown as not paid | Left without a result |
|---|---|---|---|
| nothing: this design | **0** | **0** | **0** |
| idempotency in the API | 79 | 0 | 0 |
| the idempotency key at the provider | 3 | 461 | 0 |
| webhooks and reconciliation | 0 | 484 | 506 |
| `unknown`: a timeout retried at once, with the same key | 0 | 0 | 0 |
| all of them: the queue only | **383** (€37,983 on top of €49,647 donated) | 39 | 359 |

Draining a whole availability zone at a 20× peak fails **0** of ~10,400 requests; with one API replica and no PDB, 64.5%.
The `unknown` row is zero because the mock provider is idempotent by key; Results says why it still matters with a real one.
Half of the answers lost is far more than a real provider loses, but every lost answer costs the same.

**What the operations side adds:**

- **Failures are injected, not hoped for.** The chaos check runs in CI every week and checks every donation against the provider's
  own records; every safeguard is tested by breaking it.
- **No downtime on deploys and zone loss.** One pod per zone, a PDB and graceful shutdown; a zone drained at the 20× peak runs in CI.
- **Monitoring counts donations, not CPU.** SLOs on acceptance and on the payment result; 8 alerts, each unit-tested: a queue outage
  fired an alert in 2 minutes while donors noticed nothing.
- **Ready for an incident.** A runbook for every alert and six postmortems of problems the checks found.
- **Fits a company platform.** A Helm chart, secrets from Vault through External Secrets, managed services outside the cluster;
  CI scans the code and the image for vulnerabilities and pins every action.

**[FAQ](docs/FAQ.md)**: can a donor be charged twice, what happens when the provider times out or the database goes down,
how it survives a peak and a zone loss, and what adopting it with another provider or database takes.

![A chaos run on the business dashboard](docs/images/chaos.gif)

*The run of this design, as the business dashboard showed it, and the comparison at the end. The banner says what is broken at that moment; the counts
come from the database. Payments pile up while things break and every one ends paid or declined by the bank.*

## What can go wrong

Fundraising traffic is spiky: a campaign launch or Giving Tuesday brings 20× the usual load within minutes, while payment
providers time out, send webhooks twice and clients retry. Each row is something that happens in real payments, what stops it
from costing a donor or an NPO money, and where that is proven.

| What can happen | What protects the donor | Proof |
|---|---|---|
| The donor clicks twice, or the network repeats the request | One donation per `Idempotency-Key`; the same key goes to the provider, so a repeat is never a second charge | 50 parallel requests with one key make one donation ([test](internal/donation/postgres_test.go)); [chaos run](docs/results.md#chaos-check-1000-donations-under-failures): 0 double charges |
| The service crashes or the queue is down right after a donation is accepted | The donation and its payment task are saved in one transaction and sent on once the queue is back | [outbox tests](internal/donation/postgres_test.go); [queue outage drill](docs/operations.md): paid within seconds after recovery |
| The provider charged the card, but its answer got lost | The donation is marked "unknown" instead of being charged again; the provider's webhook or a reconciliation check settles it | [chaos run](docs/results.md#chaos-check-1000-donations-under-failures) with half the answers lost: every status matches the provider's records |
| The provider is down | Payments wait in the queue and retry with growing pauses; calls stop while it is down, so it is not flooded when it comes back | [breaker tests](internal/payment/breaker_test.go); chaos run: nothing left in progress |
| A forged or repeated webhook | Webhooks are signed; each event is applied once | [signature tests](internal/webhook/signature_test.go); chaos run: duplicate webhooks dropped |
| A campaign brings a 20× peak | The API only saves the donation and answers; payments queue up and workers catch up | [load test](docs/results.md#load-a-20-peak): 0 errors, p95 under 4 ms |
| A deploy, or the loss of a whole availability zone | One copy per zone, taken out one at a time, finishing requests in flight | [zone drain at the peak](docs/results.md#zone-loss-drain-a-zone-at-the-peak): 0 failed requests out of ~10,400 |

**Scope.** The payment provider and the zones are emulated: a mock provider with configurable faults (it honours idempotency keys,
charges and then loses the answer, sends webhooks late and twice) and a kind cluster whose three nodes are labelled as zones.
Postgres, NATS, Vault and monitoring run as single containers next to the cluster, standing in for managed services.
No real payments or card data are processed.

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

## Operations

- Monitoring counts donations and payments, not CPU: the SLI is the share of donations that succeeded, and every status change
  records what settled it (the worker, a webhook or reconciliation). An agent in the cluster sends metrics to the central Prometheus.
- Three Grafana dashboards: a business view for the fundraising team, one for the engineer on call, one for watching a failure.
- 8 alerts, `page` when money is at risk now and `ticket` when it can wait a day, each with unit tests and a runbook.

Dashboards, promises (SLO) and alerts: **[Operations](docs/operations.md)** · **[Runbooks](docs/runbooks.md)** ·
**[Postmortems](docs/postmortems.md)**: six problems the checks found, written up as incidents.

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
| `docs/` | results, operations, deployment, runbooks, postmortems, FAQ |

## Next

- Scale the worker on queue lag (KEDA on JetStream consumer pending) instead of a fixed replica count.
- Two regions behind a health-checked load balancer, with failover.

## License

[MIT](LICENSE)
