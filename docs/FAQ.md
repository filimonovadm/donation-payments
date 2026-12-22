# FAQ: what this payment backend guarantees, and how you can check it

Questions a team asks before trusting a system with donations, answered the same way each time:
**what happens → how it is built → where it is proven → what it costs you.**
Every claim below links to the code, a test or a script you can run yourself.

- [Money: double charges and lost payments](#money-double-charges-and-lost-payments)
- [Failures: provider, database, workers](#failures-provider-database-workers)
- [Peaks and zones](#peaks-and-zones)
- [Running it: visibility and security](#running-it-visibility-and-security)
- [Adopting it](#adopting-it)
- [What is not covered](#what-is-not-covered)

---

## Money: double charges and lost payments

### Can a donor be charged twice?

No, and that holds at every hop, not only at the API.

- **The donor's browser retries.** Every request carries an `Idempotency-Key`. A unique index and `INSERT … ON CONFLICT DO NOTHING`
  make the database the referee: of two identical requests at the same instant, one creates the donation and the other reads it.
  The same key with a different amount is rejected with `422`: that is a different payment, not a retry.
  → [`Postgres.Create`](../internal/donation/postgres.go), [`migrations/001_init.sql`](../migrations/001_init.sql)
- **A task is delivered twice.** The queue is at-least-once. The worker skips a donation that is no longer `pending`,
  and the provider receives the same idempotency key, so a second call returns the first charge instead of making a new one.
- **The provider sends a webhook twice.** Events are stored by `event_id`; a repeat is answered `200` and changes nothing.

**Proven by:** 50 concurrent requests with one key against real Postgres under the race detector create one row
(the test fails with the index removed). The [chaos check](#how-do-i-know-any-of-this-works) sends 1,000 donations with
10% of clients repeating requests and 30% duplicate webhooks: every key is exactly one donation.

### Can a donation be accepted and then silently lost?

No. The classic loss is "saved the donation, crashed before queueing the payment". Here the donation and its payment task
are written in **one transaction** (transactional outbox); a relay publishes the task afterwards and retries until the queue
accepts it. If the queue is down, donations are still accepted and the tasks wait in the table.
→ [`migrations/002_outbox.sql`](../migrations/002_outbox.sql), [`relay.go`](../cmd/donation-api/relay.go)

Anything the normal path still misses (exhausted retries, a lost task) is caught by **reconciliation**, which asks the provider
about every donation that is stuck and settles or requeues it. The chaos check verifies the end state against the provider's
own records: no succeeded donation without a charge, no charge without a donation, nothing left open.

### What happens when the provider times out? Was the card charged or not?

We do not know, and the system says so: the donation becomes **`unknown`** instead of being retried blindly or marked failed.
This is the most dangerous failure in payments ("charged, but the answer was lost"), and the mock provider reproduces it on purpose.

The answer then comes from the provider, which is the source of truth:

1. its **webhook**, usually within seconds;
2. if the webhook never arrives, **reconciliation** asks `GET /charges/{key}` after a grace period (5 minutes),
   because a payment in flight can still appear.

Only an explicit "no such charge" turns `unknown` into `failed`; a `503` from the provider is never read as "not charged".
→ [`Processor`](../internal/payment/processor.go), [`Reconciler`](../internal/payment/reconciler.go)

### The API answered 201. Is the donation paid? What if the bank declines it?

Not yet. `201` means the donation is accepted and stored with `status: pending`; the payment happens behind the queue. The widget
asks `GET /donations/{id}` until the status is final: `succeeded` (thank the donor) or `failed` (declined by the bank, final, nothing
is retried; the donor can try another card). An `unknown` outcome looks like `pending` to the widget until a webhook or
reconciliation settles it. Accepting takes milliseconds; the result usually comes within seconds and, during a peak, after the
payments queued ahead of it (the business dashboard shows both times).

Here the charge is made server-side, as for a recurring donation on a saved card. A first card payment also needs the donor to
confirm it with their bank (3-D Secure) on the provider's page; after that, the provider's result reaches us the same way.
→ [`handler.go`](../internal/api/handler.go), [`processor.go`](../internal/payment/processor.go)

### Can two components overwrite each other's result, e.g. the webhook and the worker?

No. Every status change is a single `UPDATE … WHERE status = ANY(allowed)`: there is no read-check-write gap.
`succeeded` and `failed` are final; whoever settles first wins and the other changes nothing.
Of 20 concurrent writers in the test, exactly one succeeds. → [`Postgres.SetStatus`](../internal/donation/postgres.go)

---

## Failures: provider, database, workers

### The payment provider is down for 20 minutes. What do donors see?

Donations are still accepted (`201`) and show as `pending`. Behind the scenes:

- retries back off exponentially with jitter (1 s → 5 min), so a recovering provider is not hit by everyone at once;
- a **circuit breaker** stops calling after 5 consecutive failures and **pauses taking tasks** from the queue, so work waits in the
  queue instead of burning retry attempts; after 30 s a single trial call decides whether to resume;
- when the provider is back, the queue drains.

In the chaos run, pausing on an open breaker cut retries from 8,086 to 361. With a hanging provider, the breaker turned what would
have been 20 `unknown` donations into 5 `unknown` and 15 still `pending`, all settled once the provider recovered.
→ [`breaker.go`](../internal/payment/breaker.go), [`consumer.go`](../internal/queue/consumer.go)

### The database goes down mid-campaign.

Each request waits at most 3 s for the database and gets `503` with `Retry-After`; clients retry with the same key. Pods stay
ready: if readiness followed a shared database, the outage would empty the Service and donors would get refused connections
the API never sees, so its error budget alerts would stay quiet.
When the database returns, every retry gets the original donation, not a new one. In the chaos run Postgres was stopped for 10 s:
888 client retries, all answered with the original donation; 40 webhooks got `500`, were redelivered by the provider and applied once.

### A worker crashes in the middle of a payment.

It never acknowledged the task, so the queue hands it to another worker after 30 s. The provider gets the same key: no second charge.
On a normal shutdown (deploy, scale-down) a worker finishes the current task and hands the rest back immediately.

### What if the queue (NATS) is down?

Donations are still accepted; payment tasks wait in the outbox table and are published when the queue returns.
Readiness deliberately does not depend on the queue: a queue outage must not stop the intake of donations.
The `OutboxNotPublishing` alert pages after two minutes. Checked live: NATS down for four minutes, donors noticed nothing,
the waiting donations were paid within seconds of its return. The NATS client reconnects for as long as it takes.

---

## Peaks and zones

### Will it survive a 20× peak, like Giving Tuesday?

The API only writes the donation and its task to Postgres; calling the provider happens in workers behind a queue.
A peak becomes a longer queue, not errors. Load test, 5 → 100 requests/s with 10% repeated requests:

| | 1 worker | 3 workers |
|---|---|---|
| p95 of `POST /donations` (accepted) | 3.8 ms | 2.7 ms |
| Failed requests | 0 | 0 |
| Queue drained after the peak | ~6.5 min | ~1 min |
| p95 time to the payment result, at the base rate / over the whole run | 0.5 s / 6 min | 0.5 s / 58 s |

The peak costs donors waiting time, not errors: the last donations of the peak get their result once the payments queued
ahead of them are done. Workers scale horizontally with no code change. → [`load/donations.js`](../sandbox/checks/load/donations.js)

### What happens if a whole availability zone goes down?

In Kubernetes, the API and the workers run one replica per zone (`topologySpreadConstraints`), with a PodDisruptionBudget,
readiness probes and a `preStop` delay so a pod leaves the load balancer before it stops. Draining a whole zone at the peak
of the load test: **0 failed requests out of ~10,400**, every donation stored once and settled. The same setup with one replica
and no PDB loses 64.5% of requests: the safeguards are what make the difference.
→ [Helm chart](../deploy/helm/donation-payments), [`zone-drain.sh`](../sandbox/checks/zone-drain.sh)

### How does it deploy without downtime?

On `SIGTERM` the API fails readiness first, waits for the load balancer to notice, then finishes in-flight requests.
Rolling updates start a new pod before stopping an old one (`maxUnavailable: 0`).

---

## Running it: visibility and security

### How do I know it is healthy in production?

The main indicator is **the share of donations that succeed**, not CPU or HTTP 200s: an API can answer `201` to everything while
payments hang. Prometheus metrics and two Grafana dashboards ship with the system, one for the fundraising team and one for
the engineer on call. The engineer's shows request rate and latency per route, 5xx share, queue and outbox backlog, provider outcomes, breaker state per worker, retries, and **who settled each donation**
(worker, webhook or reconciliation: a growing share of reconciliation means the main path is losing something).
→ [`metrics.go`](../internal/metrics/metrics.go), [`sandbox/infra/monitoring`](../sandbox/infra/monitoring)

### Who gets woken up, and when?

Ten alert rules ship with the system, all about donations and payments: success rate, payments not starting, the queue not
draining, no workers, the API's error budget burning fast or slowly, the provider down, our records disagreeing with the
provider's report, retries exhausted, reconciliation settling too much. Seven of them page (money at risk now), three open a
ticket. API errors are judged against an SLO
(99.5% of requests over 30 days): the alerts fire on how fast its error budget is spent, so a three-minute blip does not page
and a slow leak still opens a ticket. Thresholds ignore what is normal: a peak that drains, a quiet night with two donations,
one worker of two restarting. Every rule has a unit test that it fires on its problem and stays quiet on the look-alike,
run in CI. Each alert links to a [runbook](runbooks.md) with what to check and what to do.
→ [`alerts.yml`](../sandbox/infra/monitoring/alerts.yml), [`alerts_test.yml`](../sandbox/infra/monitoring/alerts_test.yml)

### How would you know a donor was charged twice in production?

From the provider's own records. Every five minutes the worker reads the provider's report of the last 24 hours and compares it
with ours per donation: two successful charges for one donation, or a charge for a donation we show as failed, do not have, or
have left open for over 30 minutes. Any of these fires an alert at page level. In a drill with the provider key switched off it
counted 3 donors charged twice and 140 charged but not shown as paid, the same as the separate per-donor count, and the alert
fired. One mistake stays out of its reach: a repeated request that our API takes for a new donation looks to the provider like
two donations, each charged once; that is prevented by idempotency in the API alone.
→ [`audit.go`](../internal/payment/audit.go), [Operations](operations.md#checking-our-records-against-the-providers)

### What has gone wrong, and what did you do about it?

The checks in this repo found real problems: payments stopping for good after a queue outage longer than two minutes (a library
default), a circuit breaker multiplying retries during a provider outage, a deploy breaking the spread across zones, a chaos check
that could not catch the bug it was written for, a dashboard showing donations lost that were not, donors waiting ten seconds
while the database was down, and a database outage the error budget alerts could not see. Each is written up as a blameless
postmortem with the cause, the fix, how the fix was verified and what changed. → [`postmortems.md`](postmortems.md)

### Can someone fake a "payment succeeded" webhook?

No. Webhooks are signed with HMAC-SHA256 over the timestamp and the body, compared in constant time; a timestamp older than
5 minutes is rejected to stop replays; an unsigned or forged request gets `401`. Event storage and the status change happen
in one transaction, so an event is never recorded without its effect. → [`internal/webhook`](../internal/webhook)

### What about card data and secrets?

Card data never touches this system: donations hold an amount, a currency and a campaign; provider events hold the provider's charge ID.
No password is in the repository or the Helm chart. They live in a secret store outside the cluster (locally, a Vault container next to it)
and reach the pods through External Secrets Operator, which logs in with a short-lived service account token and may read one
path only; another service account, another path or a token for another audience is refused. When Vault is down, the pods keep
the last values and keep taking payments. Moving to a company's Vault, AWS Secrets Manager or Yandex Lockbox changes one
SecretStore, not the application. → [Deploying it](deployment.md#secrets)
Every change is scanned:
`govulncheck` for vulnerabilities our code can reach, `trivy` for the image. Both found real issues on their first run,
fixed by updating Go and a dependency.

---

## Adopting it

### Why build this if Stripe already exists?

As a product it is not new. Payment providers (Stripe, Adyen, PayPal) give idempotency keys, signed webhooks and settlement
reports; donation platforms (Donorbox, Classy, CiviCRM, GiveWP) give an NPO a ready widget; payment orchestrators
(Hyperswitch, Kill Bill) and workflow engines (Temporal) solve "do it exactly once" in general.

What none of them removes is your own side of the integration. A company that takes donations still writes its API,
its database, its queue, its worker and its webhook handler, and that is where money goes wrong: a worker that retries a
timeout with a new key, a task published after a crash that never comes, a webhook applied twice. The provider is
idempotent only for the key you send it.

This repository is that side, designed and proven under failure. With the same provider and the same queue, a version
without the safeguards charged 383 of 1,000 donors more than once in a chaos run, and one without reconciliation left
484 donors who paid shown as not paid; this one did neither ([Results](results.md#without-the-safeguards)). The same decisions apply with any provider: see the next questions.

### How do I know any of this works?

Three checks run in public GitHub Actions; the logs are open:

- **CI** on every change: formatting, vet, vulnerability scan, 120 tests under the race detector against real Postgres and NATS
  (a run with any skipped test fails), image build and scan.
- **Chaos**, weekly and when the payment path changes: 1,000 donations with half the provider answers lost, errors,
  duplicate and late webhooks, workers and Postgres stopped mid-run; 7 invariants checked against the provider's records.
- **Zone drain** when the Kubernetes setup changes: a three-zone cluster, one zone drained at the peak.

The safeguards themselves were tested by breaking them: remove the unique index, the status guard, the signature check or the PDB,
and a test or a check goes red. Run it yourself: `sandbox/up.sh && python3 sandbox/checks/chaos.py`.

### We use a different payment provider. How much changes?

One small client with three operations: create a charge with an idempotency key, look up a charge, verify a webhook signature.
Major providers (Stripe, Adyen, PayPal) support idempotency keys and signed webhooks. Most look payments up by their own ID
rather than by the idempotency key, so the adapter would store that ID next to the key. → [`internal/provider`](../internal/provider)

### We use MongoDB / Kafka / RabbitMQ, not Postgres and NATS.

The guarantees come from the design, not the products. What the design needs: a unique index and a transaction over two
writes (MongoDB has both on a replica set; its change streams can replace the relay), and a queue with acknowledgements,
delayed redelivery and deduplication (RabbitMQ with a delayed-retry setup; Kafka with a consumer that commits after processing
and a retry topic).

### What would production need on top of this?

A managed database with replicas across zones and backups; a three-node JetStream cluster; a migration tool; the company's
secret store behind the same External Secrets setup, with dynamic database credentials and pods restarted on a secret change; autoscaling workers on queue lag (KEDA) instead of CPU; Alertmanager routing alerts to the team's chat and pager.
The application code does not change.

---

## What is not covered

Stated plainly, so nothing here surprises you later:

- **The payment provider is a mock** with configurable faults; it behaves like a real one where it matters (idempotency keys,
  durable charges, lost answers, signed duplicate webhooks), but no real money moves.
- **Postgres, NATS and Vault run as single containers** outside the cluster, standing in for managed services; their own
  availability (replicas across zones) is what those services provide and is not tested here.
- **Performance numbers come from a laptop and a CI runner.** They show where the limits are and how the system scales,
  not production capacity.
- **No donor-facing pieces:** no payment page or 3-D Secure flow, no push of the result to the widget (it polls), no receipt
  e-mail or notification to the NPO.
- **Multi-region failover is not built.** The design for it: asynchronous replication plus reconciliation against the provider
  to close the replication gap.
