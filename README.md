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
avoids it. In the chaos runs 1,000 donations go through the same failures every time (half of the provider's answers lost, 1 call
in 10 failing, webhooks sent twice, workers stopped, the database down), once as is and once with the mistake put back
into the code ([Results](docs/results.md)). Each "chaos run" link opens the patch that puts the mistake back.

| The mistake | What it cost | Measured by | How it is avoided here |
|---|---|---|---|
| A repeated request (a double click, a retry after a network error) is treated as a new donation | 79 of 1,000 donors charged twice | [chaos run](sandbox/checks/without-safeguards/2-no-api-idempotency.patch) | One donation per `Idempotency-Key`, enforced by a unique index in the database |
| A retry or a status check reaches the provider under a new idempotency key | 461 donors who paid were shown as declined | [chaos run](sandbox/checks/without-safeguards/1-no-provider-key.patch) | The donor's key goes with every call to the provider, so a retry or a check finds the same charge |
| Nobody listens to the provider's webhooks or checks its records | 484 donors who paid were never shown as paid; 506 donations stuck | [chaos run](sandbox/checks/without-safeguards/4-no-webhooks-or-reconciliation.patch) | Signed webhooks, each applied once, and a reconciliation pass every minute |
| The donation is saved, then the service crashes before the payment is queued | the donation is accepted and never charged | [integration test](internal/donation/postgres_test.go) | The donation and its payment task are saved in one transaction (outbox) |
| Every worker keeps calling a provider that is down | 8,086 retries in one run instead of 361 | [chaos run, before the fix](docs/results.md#chaos-check-1000-donations-under-failures) | Retries with growing pauses; workers stop taking tasks while the provider is down |
| A deploy or a lost zone takes requests down | 64.5% of requests failed with one API replica and no PDB | [zone drain at a 20× peak](sandbox/checks/zone-drain.sh) | One pod per zone, at least two kept running, graceful shutdown |

With the first three mistakes and a blind retry of timeouts together, 383 of 1,000 donors were charged more than once.
Each donor gave a random amount from €1 to €100, €49,647 in all; the 780 extra charges took another €37,983 from them.
With this design no donor was charged twice and none was left without a result. Half of the answers lost is far more than a real provider loses, but each lost answer costs the same. A blind retry with the
same key did no harm against this mock provider; [Results](docs/results.md#without-the-safeguards) explains why the
`unknown` status still matters with a real one.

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

## Operations: knowing before donors do

This is the SRE side of the work. Even with the mistakes above avoided, things break in production: the queue goes down,
the provider stops answering, a deploy goes wrong. Monitoring here watches what a donor sees and what costs money, so the on-call engineer hears about it
in minutes and knows what to do. Each status change records what settled the donation (the worker, a webhook or
reconciliation), which is how a quietly failing path shows up. API errors are judged against an SLO, 99.5% of donation
requests answered without 5xx over 30 days: the alerts fire on how fast that error budget is spent, so a short blip does
not wake anyone and a slow leak still opens a ticket.

| What breaks in production | The signal | Alert (opens its runbook) |
|---|---|---|
| The queue is down: donations are accepted, payments do not start | tasks wait in the outbox | [`OutboxNotPublishing`](docs/runbooks.md#outboxnotpublishing), page, fires after 2 min |
| All payment workers are gone | no worker answers the metrics scrape | [`NoPaymentWorkers`](docs/runbooks.md#nopaymentworkers), page, fires after 2 min |
| The provider is down | the circuit breaker has not closed for 10 min | [`PaymentProviderUnavailable`](docs/runbooks.md#paymentproviderunavailable), page |
| Payments are stuck after a peak | over 1,000 tasks waiting for 15 min | [`PaymentQueueNotDraining`](docs/runbooks.md#paymentqueuenotdraining), page |
| Donations stop going through | under 90% succeed for 10 min, with enough traffic to tell | [`DonationSuccessRateLow`](docs/runbooks.md#donationsuccessratelow), page |
| Donation requests fail (usually the database) | 5xx spend the 30-day error budget of 0.5% 14.4× too fast | [`DonationErrorBudgetBurnFast`](docs/runbooks.md#donationerrorbudgetburn), page |
| A donor is charged twice, or charged and not shown as paid | [the provider's report disagrees with our records](docs/operations.md#checking-our-records-against-the-providers) | [`ProviderRecordsMismatch`](docs/runbooks.md#providerrecordsmismatch), page |
| The normal path is losing payments | reconciliation settles over 10% of donations | [`ReconciliationSettlingTooMuch`](docs/runbooks.md#reconciliationsettlingtoomuch), ticket |

The rules are in [`alerts.yml`](sandbox/infra/monitoring/alerts.yml); CI tests each one with `promtool` (it fires on its
problem and stays quiet on a peak that drains). `page` and `ticket` are labels for routing: here alerts fire in Prometheus,
and sending a page to a phone or a ticket to a tracker is Alertmanager's job in the company's setup.
Alerts were also tried on real outages. Stopping the queue for four minutes fired `OutboxNotPublishing` in two and
found two bugs; stopping the database showed that the API's own error metrics could not see it, because failed readiness
took every pod out of the Service. Both are fixed, and these and five other problems the checks found are written up as
[postmortems](docs/postmortems.md). Dashboards, SLOs and all alerts:
[Operations](docs/operations.md).

The DevOps side, delivery into a company's platform, is covered in [Deploying it](docs/deployment.md): the Helm chart, secrets from Vault
through External Secrets, managed services outside the cluster, and CI that tests, scans and builds every change.

## Try it

**In the browser, nothing to install:**

[![Open in GitHub Codespaces](https://github.com/codespaces/badge.svg)](https://codespaces.new/filimonovadm/donation-payments)

1. Open the codespace and wait about 10 minutes while it brings up the cluster and the services next to it. It is ready when
   the terminal says `✅ Ready. A test donation went through`.
2. Grafana opens on the **business view**: who pressed "Donate" and how each payment ended.
3. In the terminal run `python3 sandbox/checks/chaos.py -n 300`.
4. Watch donations survive a lost provider, stopped workers and a database outage. The last line says whether all went well:
   `✅ All 7 checks passed: 300 donations, none charged twice, none lost`.

The default 2-core codespace is enough for this check; the load test and the zone drain need a bigger machine.
A codespace uses the free monthly Codespaces quota of whoever opens it.

Running it locally, the tests and CI: [docs/running.md](docs/running.md).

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
| `docs/` | how it works and its trade-offs, results, running and testing, operations, deployment, runbooks, postmortems, FAQ |
