# donation-payments

[![CI](https://github.com/filimonovadm/donation-payments/actions/workflows/ci.yml/badge.svg)](https://github.com/filimonovadm/donation-payments/actions/workflows/ci.yml)
[![Chaos](https://github.com/filimonovadm/donation-payments/actions/workflows/chaos.yml/badge.svg)](https://github.com/filimonovadm/donation-payments/actions/workflows/chaos.yml)
[![Zone drain](https://github.com/filimonovadm/donation-payments/actions/workflows/zone-drain.yml/badge.svg)](https://github.com/filimonovadm/donation-payments/actions/workflows/zone-drain.yml)
![Go](https://img.shields.io/github/go-mod/go-version/filimonovadm/donation-payments)
![Kubernetes](https://img.shields.io/badge/Kubernetes-3%20zones-326CE5?logo=kubernetes&logoColor=white)
![NATS JetStream](https://img.shields.io/badge/NATS-JetStream-27AAE1?logo=natsdotio&logoColor=white)
![Postgres](https://img.shields.io/badge/Postgres-17-4169E1?logo=postgresql&logoColor=white)

Payment intake backend for online fundraising. Donors give to non-profits through a widget embedded on the NPO's site,
and the backend must accept every donation exactly once: through traffic peaks, payment provider failures and the loss of a whole availability zone.

I designed this system and built it end to end: API, data model, queueing, failure handling, observability and load testing.

**At a glance**, every number below is produced by a script in this repo and can be re-run:

- **0 double charges, 0 lost donations** in a chaos run: 1,000 donations, 50% provider timeouts, 10% errors, duplicate and late webhooks,
  workers stopped and Postgres down mid-run. Checked against the provider's own records.
- **20× traffic peak** (5 → 100 requests/s): p95 under 4 ms, 0 errors. The peak becomes a queue, not an outage.
- **A whole availability zone drained at the peak** in Kubernetes: 0 failed requests out of ~10,400. Runs in CI on every change to the cluster setup.
- **8 alerts on donations and payments, each unit-tested**: a queue outage paged the on-call in 2 minutes while donors noticed nothing.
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

**Scope.** The payment provider and the zones are emulated (a mock provider with configurable faults; Docker Compose,
or a kind cluster whose three nodes are labelled as zones), so the whole system, including failure injection, runs on one machine.
In Kubernetes the stateless services are spread over the zones; Postgres, NATS and the provider are single instances in one zone,
so losing *that* zone is not covered: in production they would be a managed database and a 3-node JetStream cluster. No real payments or card data are processed.
The mock provider behaves like a real one where it matters: it honours idempotency keys, keeps its charges across restarts,
charges and then loses the answer, and sends signed webhooks late and twice.

**Two environments, one product.** The same code and the same images run in two independent setups, each with its own
database and queue; nothing is shared between them. Every result below says which one it comes from.

| | Docker Compose | Kubernetes (kind) |
|---|---|---|
| Proves | the payment logic under failure: no double charge, nothing lost, peaks absorbed | operations: zones, rolling deploys, disruption budgets, secrets from Vault |
| Results | chaos check, load test, dashboards, alert drill | zone drain, Vault access and outage checks |
| Runs on | a laptop in seconds, GitHub Codespaces, the Chaos workflow | a laptop, the Zone drain workflow |

What goes into a company is neither: it is the Helm chart, with the company's own database, queue and secret store
(see [how it fits into a company](#infrastructure-how-it-fits-into-a-company)).

## Architecture

Green boxes and solid arrows are implemented; grey dashed ones are planned.

```mermaid
flowchart LR
    donor(["Donor<br/>widget on an NPO site"])

    subgraph edge ["Edge"]
        lb["Global LB / GeoDNS<br/>health checks"]
    end

    subgraph region ["Region · Docker Compose or Kubernetes across 3 zones"]
        api["donation-api<br/>Idempotency-Key<br/>outbox relay"]
        db[("Postgres<br/>donations · outbox<br/>provider_events")]
        q[["NATS JetStream<br/>work queue, dedup"]]
        worker["payment-worker<br/>retries · circuit breaker<br/>reconciliation"]
        wh["POST /webhooks/provider<br/>HMAC · event_id"]
    end

    psp["Mock payment provider<br/>timeouts · 5xx · late and<br/>duplicate webhooks"]
    obs["Prometheus + Grafana<br/>SLI: successful donations"]

    donor --> api
    donor -.-> lb -.-> api
    api --> db
    api -->|relay| q --> worker --> psp
    worker --> db
    psp -->|webhook| wh --> db
    worker -->|status lookup| psp
    api -->|metrics| obs
    worker -->|metrics| obs

    classDef done fill:#d3f9d8,stroke:#2b8a3e,color:#1b4332
    classDef planned fill:#f1f3f5,stroke:#868e96,stroke-dasharray:5 5,color:#495057
    classDef ext fill:#e7f5ff,stroke:#1971c2,color:#0b3d6b
    class api,db,q,worker,wh,obs done
    class lb planned
    class donor,psp ext
```

### Life of one donation

```mermaid
sequenceDiagram
    autonumber
    participant D as Donor widget
    participant A as donation-api
    participant DB as Postgres
    participant Q as JetStream
    participant W as payment-worker
    participant P as Payment provider

    D->>A: POST /donations + Idempotency-Key
    A->>DB: one transaction: donation (pending) + outbox row
    A-->>D: 201 Created (a repeat gets 200 and the same donation)
    A->>Q: relay publishes the task, message ID = key
    Q->>W: deliver (at-least-once)
    W->>P: charge with the same idempotency key
    alt answer in time
        P-->>W: succeeded / declined
        W->>DB: succeeded / failed
    else 5xx or no connection
        W->>Q: retry later, backoff with jitter
    else timeout: the money may be taken
        W->>DB: unknown, no blind retry
    end
    P-)A: signed webhook, event_id (may come late or twice)
    A->>DB: one transaction: store event + set status
    Note over W,P: every minute: reconciliation asks the provider about<br/>unknown and stuck pending donations
```

Status changes follow fixed rules (`pending → succeeded | failed | unknown`, `unknown → succeeded | failed`) and are checked
inside the `UPDATE` itself, so the worker, a webhook and reconciliation can race without overwriting a final status.

## Infrastructure: how it fits into a company

The system is split along the line most companies already draw between a platform team and a product team.
The **platform** gives a cluster spread over zones, a secret store, monitoring and managed data services; the **application**
arrives as one Helm chart that asks for them by name and never carries a password. In a company it looks like this:

```mermaid
flowchart LR
    donor(["Donors<br/>widget on NPO sites"])
    psp["Payment provider<br/>external"]

    subgraph company ["Company infrastructure"]
        subgraph cluster ["Kubernetes cluster · 3 zones"]
            ingress["Ingress /<br/>load balancer"]
            subgraph ns ["namespace donations · Helm chart from this repo"]
                api["api × 3<br/>one per zone · PDB · HPA"]
                worker["worker × 3<br/>one per zone · PDB"]
                secret["ExternalSecret<br/>→ Secret"]
                mon["alert rules · dashboards<br/>(files in this repo)"]
            end
            eso["External Secrets<br/>Operator"]
            prom["Prometheus"]
        end
        pg[("Managed Postgres<br/>replicas in 3 zones")]
        nats[["NATS JetStream<br/>3 nodes · R3"]]
        vault[("Vault · Secrets Manager<br/>Yandex Lockbox")]
        graf["Grafana · long-term metrics<br/>central, all clusters"]
        cd["CI · registry ·<br/>GitOps (Argo CD)"]
    end

    donor --> ingress --> api
    api --> pg
    api --> nats --> worker
    worker --> pg
    worker --> psp
    psp -->|signed webhooks| ingress
    vault --> eso --> secret
    secret --> api
    secret --> worker
    prom -->|scrapes /metrics| api
    prom -->|scrapes /metrics| worker
    mon -.-> prom
    prom --> graf
    cd -->|helm upgrade| ns

    classDef app fill:#d3f9d8,stroke:#2b8a3e,color:#1b4332
    classDef plat fill:#e7f5ff,stroke:#1971c2,color:#0b3d6b
    classDef ext fill:#f1f3f5,stroke:#868e96,color:#343a40
    class api,worker,secret,mon app
    class ingress,eso,prom,pg,nats,vault,graf,cd plat
    class donor,psp ext
```

Green is what this repository ships: one Helm chart, plus alert rules and dashboards as files. Blue is what the company's
platform already runs. In the local kind setup the blue boxes are stand-ins: Postgres, NATS and the mock provider run inside
the cluster as single pods, Vault is a container next to it, and Prometheus and Grafana run only in Docker Compose
(see [the two local setups](#run)).

**Secrets, end to end.** No password is in the repository, in the chart or in a values file. The chain is the one
a company would run, and it runs in the local cluster too ([`scripts/k8s-up.sh`](scripts/k8s-up.sh)):

```mermaid
sequenceDiagram
    autonumber
    participant Sec as Security team<br/>(locally: k8s-up.sh)
    participant V as Vault
    participant E as External Secrets<br/>Operator
    participant K as Kubernetes API
    participant P as api / worker pods
    Sec->>V: write secret/donations (db-password, webhook-secret)
    E->>K: short-lived token for service account vault-reader, audience "vault"
    E->>V: log in with that token (Kubernetes auth, role "donations")
    V->>K: TokenReview: is this token real, whose is it?
    V-->>E: read-only access to secret/donations, nothing else
    E->>K: create / update Secret donation-secrets (every minute)
    P->>K: read the Secret at start
```

What was checked on the running cluster:

| Situation | What happens |
|---|---|
| Another service account in the same namespace logs in to Vault | refused (403) |
| `vault-reader` asks for a path other than `secret/donations` | refused (403) |
| A token issued for another audience is replayed against Vault | refused (403) |
| A value is changed in Vault | the Secret in the cluster follows within 40 s; pods pick it up on restart (webhooks signed with the new value accepted) |
| Vault is down | the Secret keeps its last value; pods restart and payments go through |
| Vault comes back empty | the Secret is not wiped; the error is visible on the `ExternalSecret` |

Locally Vault runs **outside the cluster**, as a company's Vault does: a container next to the kind nodes, in dev mode (in memory).
To check tokens from outside, Vault gets the API address, the cluster's CA certificate and a token of a service account that may
only call TokenReview ([`deploy/kind/vault-auth.yaml`](deploy/kind/vault-auth.yaml)); inside the cluster it is reached as
`vault.vault.svc`, a Service pointing at the outside address. The passwords and Vault's root token are generated once
into a git-ignored file and written to Vault on every run. Vault is under the BSL licence; [OpenBao](https://openbao.org), its open-source fork, works the same here.

**Plugging it into a company.** Copy [`values-production.example.yaml`](deploy/helm/donation-payments/values-production.example.yaml),
fill in a handful of values; nothing in the templates or the code changes:

| Piece | Here | In a company | What to change |
|---|---|---|---|
| Kubernetes | kind, three nodes labelled as zones | EKS, GKE, Yandex Managed Kubernetes: nodes carry `topology.kubernetes.io/zone` already | nothing |
| Secrets | Vault in dev mode, a container outside the cluster | the company's Vault, AWS Secrets Manager, Yandex Lockbox | a `ClusterSecretStore` from the platform team; `externalSecret.secretStoreRef`, `remotePath` |
| Database | Postgres StatefulSet in one zone | managed Postgres with replicas across zones | `postgres.enabled=false`, `database.host`, `sslmode=require` |
| Queue | one NATS pod | 3-node JetStream cluster, R3 streams | `nats.enabled=false`, `natsUrl` |
| Payment provider | mock with injected faults | the provider's test mode, then live | `providerUrl`, and a client for its API ([one interface](internal/payment/processor.go)) |
| Images | built locally, loaded into kind | the company registry, pushed by CI | `image.repository`, `image.tag` |
| Deploys | `scripts/k8s-up.sh` | GitOps (Argo CD, Flux) or `helm upgrade` from CI | a values file per environment |
| Monitoring | Prometheus and Grafana in Docker Compose | the company's Prometheus stack | pods carry scrape annotations; load [`alerts.yml`](deploy/prometheus/alerts.yml) and the [dashboards](deploy/grafana/dashboards) |

## Results

### Chaos check: 1000 donations under failures

*Environment: Docker Compose.*

[`scripts/chaos.py`](scripts/chaos.py) sends 1000 donations over a minute to a stack set up to fail, then checks the result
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

Numbers from one run: 947 succeeded and 53 failed; 888 client retries while Postgres was down, all answered with the original donation;
1,298 webhooks delivered, 298 duplicates dropped by `event_id`, 40 answered `500` while the database was down and delivered again;
everything settled within 8 minutes.

The check was itself tested on a broken worker (one that treats a timeout as a decline). At first it passed, because the webhook
always arrived before the worker's timeout; delaying webhooks made it fail as it should.
It also found a design flaw: a worker with an open circuit breaker kept taking tasks and failing them, which burned retry attempts.
Pausing the consumer while the breaker is open cut retries from 8,086 to 361 in the same scenario.

![Business view of a chaos run](docs/images/grafana-chaos.png)

*The business dashboard after a shorter run (400 donations, same faults). The counts at the top come straight from the database:
every donation ended succeeded or declined, none is still in progress. The orange spike is the 10 seconds Postgres was down:
the widget retried with the same key, so no donor was charged twice.*

### Load: a 20× peak

*Environment: Docker Compose.*

[`load/donations.js`](load/donations.js) (k6): 5 requests/s, then 100 requests/s for a minute; 10% of requests are repeated with the same key.

| | 1 worker | 4 workers |
|---|---|---|
| Requests | 10,395 | 10,395 |
| p95 of `POST /donations` | 3.8 ms | 3.2 ms |
| Failed requests / replay mismatches | 0 / 0 | 0 / 0 |
| Tasks waiting when the peak ended | 6,889 | ~1,000 |
| Time to drain the queue after the peak | ~6.5 min | ~20 s |

The API takes the peak at a steady few milliseconds because it only writes the donation and its outbox row;
the peak turns into a queue, not into errors. The worker is the bottleneck (about 18 donations/s per replica with a 50 ms provider)
and scales out with no code change. In Kubernetes it should scale on queue lag, not CPU: it spends its time waiting for the provider.
All numbers come from one laptop and a mock provider: they show where the limits are and how the system scales, not production capacity.

![Business view of the 20x peak](docs/images/grafana-load.png)

*The 20× peak with one worker. Donors see no difference: confirmation in about 5 ms throughout. Payments pile up while the
peak lasts (~7,000 in progress) and one worker clears them at a steady ~18 per second; every one of the 9,449 succeeded.*

### Zone loss: drain a zone at the peak

*Environment: Kubernetes (kind), three nodes labelled as zones.*

[`scripts/zone-drain.sh`](scripts/zone-drain.sh) runs the same k6 peak inside the kind cluster and runs `kubectl drain`
on the zone-a node on the way up to 100 requests/s. Its API pod and worker pod are evicted and rescheduled into zone-b and zone-c.

| | Result |
|---|---|
| Requests during the run | 10,394 |
| Failed requests | 0 |
| p95 of `POST /donations` | 3.4–12.6 ms |
| Donations stored / requests that create one | 9,449 / 9,449 |
| Left `pending` or `unknown` after the run | 0 |

What makes it work: three API replicas, one per zone (`topologySpreadConstraints`); a PDB that keeps at least two
available, so a drain evicts one at a time; readiness on `/readyz` and a 5 s `preStop` sleep, so a pod leaves the Service
before it stops taking requests; and the worker hands unfinished tasks back to the queue on SIGTERM.
The check was run against a broken setup too: one API replica pinned to zone-a and no PDB gave 64.5% failed requests.

## Observability

*Environment: Docker Compose (Prometheus and Grafana run there; the Kubernetes pods carry scrape annotations for a cluster's own Prometheus).*

Prometheus scrapes the API and every worker replica; Grafana comes up with three provisioned dashboards:

| Dashboard | For | Shows |
|---|---|---|
| **Donations: business view** (home) | a fundraising or product team | donations received, payments succeeded, declined, still in progress (exact counts from the database), donor wait time, payments in progress |
| **Chaos run** | anyone watching a failure | four questions: are donations accepted, how much work waits, who settles donations, what the provider did |
| **Donations** | engineers on call | everything below |


- **SLI:** the share of donations that succeeded, from `donation_status_changes_total{status, source}`, not from CPU or HTTP codes.
  `source` shows what settled each donation: the worker, a webhook or reconciliation.
- **Waiting work:** queue lag (`queue_pending_tasks`) and `outbox_backlog`.
- **Provider:** calls by result (`succeeded`, `declined`, `timeout`, `error`, `breaker_open`), latency, circuit breaker state per worker.
- **API:** requests, 5xx share and p95 by route pattern (`GET /donations/{id}`, never the raw path).
- Retries, give-ups, reconciliation requeues, webhooks by result.

## Operations: knowing before donors do

Resilience keeps donations safe; operations make sure people find out when something breaks, without being woken up for nothing.
For a fundraising platform the cost of a problem is counted in donations: a payment path that is quietly stuck through
a campaign evening loses money and trust, and the team learns about it from angry donors the next morning.

![An alert firing while the message queue is down](docs/images/alert-firing.png)

*Docker Compose. NATS stopped for four minutes on the local stack. The API kept accepting donations into the outbox, `OutboxNotPublishing`
fired after two minutes, and when NATS came back the twelve waiting donations were paid within seconds and the alert cleared.
This check found two real bugs, both fixed: after two minutes the NATS client gave up reconnecting for good, and the backlog
gauge read 0 exactly while tasks piled up.*

**What the service promises** (service level objectives, measured by the tests and runs above):

| Promise to donors and the NPO | Target | How it is measured |
|---|---|---|
| A donation is confirmed quickly | 95% of requests under 300 ms | `http_request_duration_seconds`; k6 fails the run above it |
| A donation is accepted | under 1% of requests fail | `http_requests_total` by code; k6 threshold |
| A charged donation is never lost or charged twice | 0, always | chaos check against the provider's records, in CI weekly |
| Every donation gets a final answer | nothing in progress for long | `queue_pending_tasks`, `outbox_backlog`, reconciliation |

**Alerts** ([`deploy/prometheus/alerts.yml`](deploy/prometheus/alerts.yml)): `page` means money is at risk now, `ticket` means look today, nothing is lost yet.

| Alert | What it means in plain words | Fires after | Level |
|---|---|---|---|
| `DonationSuccessRateLow` | fewer than 90% of donations succeed; not raised on a quiet night with a handful of donations | 10 min | page |
| `OutboxNotPublishing` | donations are accepted but payments do not start (queue down) | 2 min | page |
| `PaymentQueueNotDraining` | over 1,000 payments have waited for 15 minutes; a peak that clears does not count | 15 min | page |
| `NoPaymentWorkers` | nothing is processing payments | 2 min | page |
| `DonationAPIErrors` | over 5% of donation requests fail | 5 min | page |
| `PaymentProviderUnavailable` | the circuit breaker has not closed for 10 minutes: the provider is down | 10 min | page |
| `PaymentRetriesExhausted` | a payment ran out of retries; reconciliation will settle it | at once | ticket |
| `ReconciliationSettlingTooMuch` | the safety net settles over 10% of donations: webhooks or tasks are going missing | 15 min | ticket |

Each alert links to its **[runbook](docs/runbooks.md)**: what donors see, what to check, what to do, when to escalate.
Every alert has a unit test ([`alerts_test.yml`](deploy/prometheus/alerts_test.yml), `promtool test rules`, run in CI):
it fires on its problem and stays quiet on the normal situation that looks like it, such as a peak that drains or one worker of two restarting.
Each test was checked by breaking the rule: a plain queue threshold pages on every peak, and a missing `for` pages on a blip.

**What this gives the business**

- **Problems found in minutes, not from donor complaints.** Each alert is about donations and payments, not CPU or disk, so it fires when donors are affected and only then.
- **No lost money during an outage.** The design keeps donations safe while something is down; the alert tells the team to fix the cause, not to recover lost data.
- **No alert fatigue.** Thresholds ignore normal peaks and quiet hours, and only "money at risk now" wakes someone up. An on-call engineer who trusts the pager reacts faster.
- **Every number is checkable.** The dashboard counts come from the database, and the alerts are tested like code, so a release cannot silently break monitoring.

Routing to people (Alertmanager to Slack or PagerDuty) is left out: it is configuration for a specific team.

**[Postmortems](docs/postmortems.md)**: five problems the checks found, written up as incidents (cause, fix, lessons):
payments stopping for good after a two-minute queue outage, a circuit breaker turning an outage into 8,000 retries,
a deploy that put two of three pods in one zone, a chaos check that could not fail, and a dashboard that showed 29 donations lost that were not.

## Run

Two independent setups of the same system, each with its own database and queue. Nothing starts on its own:
each is started by a command, by you, by a codespace or by a CI workflow (on separate machines there).

```mermaid
flowchart TB
    subgraph k8s ["2 · Kubernetes"]
        direction LR
        subgraph kind ["kind cluster · 3 zones"]
            direction LR
            k_api["api × 3"] --> k_pg[("Postgres")]
            k_api --> k_nats[["NATS"]] --> k_worker["worker × 3"] --> k_psp["mock provider"]
            k_eso["External Secrets<br/>Operator"]
        end
        vault[("Vault container<br/>outside the cluster")]
        vault --> k_eso
    end

    subgraph compose ["1 · Docker Compose"]
        direction LR
        c_api["api"] --> c_pg[("Postgres")]
        c_api --> c_nats[["NATS"]] --> c_worker["worker"] --> c_psp["mock provider"]
        c_mon["Prometheus · Grafana"]
    end

    classDef c fill:#fff4e6,stroke:#e8590c,color:#7c2d12
    classDef k fill:#e7f5ff,stroke:#1971c2,color:#0b3d6b
    class c_api,c_pg,c_nats,c_worker,c_psp,c_mon c
    class k_api,k_pg,k_nats,k_worker,k_psp,k_eso,vault k
```

| Setup | Started with | Started by |
|---|---|---|
| 1 · Docker Compose | `docker compose up` | you, a GitHub codespace (on opening), the Chaos workflow |
| 2 · Kubernetes | `scripts/k8s-up.sh` | you, the Zone drain workflow |

The CI workflow starts neither: it runs the tests against its own Postgres and NATS containers.

**In the browser, nothing to install:**

[![Open in GitHub Codespaces](https://github.com/codespaces/badge.svg)](https://codespaces.new/filimonovadm/donation-payments)

The codespace builds and starts the whole stack (about 3 minutes) and opens Grafana. Open the **Chaos run** dashboard, then in
the terminal run `python3 scripts/chaos.py -n 300` and watch donations survive a lost provider, stopped workers and a database
outage; the script ends with its 7 checks. A codespace uses the free monthly Codespaces quota of whoever opens it.

**Locally:**

```bash
docker compose up -d --build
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
| Mock provider | http://localhost:8091 (`GET /charges` lists every charge) |
| NATS monitoring | http://localhost:8222 |

Faults are set through environment variables, for example:

```bash
MOCK_TIMEOUT_RATE=0.5 MOCK_WEBHOOK_DUP_RATE=0.3 docker compose up -d   # a provider that loses half its answers
docker compose up -d --scale worker=4                                  # more workers
python3 scripts/chaos.py                                                # the full chaos check (~8 min)
docker compose --profile load run --rm k6                               # the load test (~3 min)
```

In Kubernetes (needs [kind](https://kind.sigs.k8s.io), kubectl and Helm):

```bash
scripts/k8s-up.sh                   # cluster with zone-a/b/c, image, metrics-server, the Helm release
scripts/zone-drain.sh               # drain zone-a under the 20x peak and check (~5 min)
kind delete cluster --name donations && docker rm -f donations-vault
```

`k8s-up.sh` also starts Vault next to the cluster (container `donations-vault`, UI on http://localhost:8200), installs
External Secrets Operator into it and keeps the generated passwords and Vault's token in the git-ignored `.kind-secrets`. To install into another cluster, see [how it fits into a company](#infrastructure-how-it-fits-into-a-company):

```bash
helm install donations deploy/helm/donation-payments -n donations -f values-production.yaml
```

Every setting is listed in [`.env.example`](.env.example).

## Test

```bash
go test ./...                       # unit tests, no infrastructure needed
docker compose up -d postgres nats
TEST_DATABASE_URL='postgres://donation:donation-dev@localhost:5433/donation?sslmode=disable' \
TEST_NATS_URL=nats://localhost:4222 \
  go test ./... -race -count=1      # plus integration tests against real Postgres and NATS
```

Integration tests run in their own database (`donation_test`, recreated with all migrations on every run) and their own stream,
so they can run next to the live stack. The key tests were checked against deliberately broken code: remove the protection,
the test fails.

**CI** ([`.github/workflows`](.github/workflows)), all results public in the Actions tab:

| Workflow | When | What |
|---|---|---|
| CI | every push and pull request | gofmt, `go vet`, `govulncheck`, all tests with `-race` against real Postgres and NATS, alert rule tests (`promtool`), Helm chart lint and render, image build, `trivy` image scan |
| Chaos | payment path changes, weekly, on demand | the compose stack and `scripts/chaos.py` with 1,000 donations |
| Zone drain | Kubernetes setup changes, on demand | kind with three zones, zone-a drained at the 20× peak |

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
  (`docker compose exec -T postgres psql -U donation -d donation < migrations/00N_*.sql`). A real deployment needs a migration tool.
- **The API's HPA scales on CPU.** It is enough for a handler that only writes to Postgres; the worker should scale on
  queue lag, which needs KEDA or a custom metrics adapter and is not set up here.
- **Local defaults in Docker Compose.** The database password (also in the Grafana data source and the CI test database) and the webhook secret
  in `docker-compose.yml` are local defaults for the laptop stack. The Kubernetes setup has none: its passwords come from Vault.

## Layout

| Path | What |
|---|---|
| `cmd/donation-api` | HTTP API, outbox relay, graceful shutdown |
| `cmd/payment-worker` | queue consumer, payment processor, reconciliation loop, `/metrics` on :9100 |
| `cmd/mock-provider` | the fake payment provider |
| `internal/api` | handlers, validation, webhook endpoint |
| `internal/donation` | donation types, Postgres store (idempotent create, outbox, status rules, events) |
| `internal/queue` | JetStream stream, publisher, consumer with backoff and pause |
| `internal/payment` | processor, circuit breaker, reconciler |
| `internal/provider` | HTTP client for the provider |
| `internal/mockprovider` | mock provider: idempotency, faults, journal file, webhooks |
| `internal/webhook` | HMAC signing and verification, event format |
| `internal/metrics` | all Prometheus metrics and the HTTP middleware |
| `migrations` | SQL schema |
| `scripts/chaos.py` | chaos check |
| `load/donations.js` | k6 load test |
| `.github/workflows` | CI (lint, tests, vulnerability scans, image), chaos check, zone drain in kind |
| `deploy/helm/donation-payments` | Helm chart: API, workers, PDB, HPA, zone spread; in-cluster Postgres, NATS and mock provider, each optional |
| `deploy/kind` | the 3-zone kind cluster, the cluster side of the outside Vault, the SecretStore, the k6 job for the zone drain |
| `docs/runbooks.md`, `docs/postmortems.md` | what to do for each alert; problems found and how they were fixed |
| `deploy/prometheus`, `deploy/grafana` | Prometheus config, alert rules and their tests, Grafana provisioning and dashboards |
| `scripts/k8s-up.sh`, `scripts/zone-drain.sh` | bring up kind, drain a zone under load |

## Next

- Scale the worker on queue lag (KEDA on JetStream consumer pending) instead of a fixed replica count.
- Two regions behind a health-checked load balancer, with failover.
