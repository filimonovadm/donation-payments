# Runbooks

One section per alert in [`alerts.yml`](../sandbox/infra/monitoring/alerts.yml); each alert links here through its
`runbook_url`. Every section answers the same questions: what is happening, what donors see, what to check, what to do,
when to escalate.

The application runs in Kubernetes (namespace `donations`); Postgres and NATS are outside the cluster, here the containers
`donations-postgres` and `donations-nats` (in a company: the managed services and their consoles).

Two things hold during every incident below, and they shape every decision:

- **Nothing is lost while you work.** Donations are written to Postgres before the donor gets an answer, payment tasks wait in
  the outbox or the queue, and reconciliation settles anything left `pending` or `unknown`. Fix the cause; do not repair data by hand.
- **Never charge again "to be safe".** Retries reuse the idempotency key, so the provider will not charge twice. A manual charge
  outside the system would.

Useful everywhere:

```bash
# Where donations stand right now
docker exec donations-postgres psql -U donation -d donation -c \
  "SELECT status, count(*), min(created_at) AS oldest FROM donations GROUP BY 1"
# Recent worker events
kubectl -n donations logs deploy/worker --since=15m | grep -E '"level":"(WARN|ERROR)"'
```

Dashboards: **Donations: business view** (what donors and the NPO see), **Donations: on-call engineer** (everything an engineer needs).

---

## DonationSuccessRateLow

**What:** fewer than 90% of donations settled in the last 10 minutes succeeded, with enough traffic for that to mean something.

**Donors see:** their payment declined or failed.

**Check:**
1. "What the provider answers" on the **Donations: on-call engineer** dashboard. Many `declined`: the provider or the bank declines; many
   `error` or `timeout`: the provider is failing (see [PaymentProviderUnavailable](#paymentproviderunavailable)).
2. Did a release just go out? `kubectl -n donations rollout history deploy/worker`
3. A single campaign or currency? `SELECT campaign_id, currency, status, count(*) FROM donations WHERE created_at > now() - interval '30 minutes' GROUP BY 1,2,3`

**Do:**
- Declines by the provider: contact the provider, check their status page; nothing to fix on our side.
- After a release: `kubectl -n donations rollout undo deploy/worker`.

**Escalate:** to the provider's support if declines are not explained by card data; to the product team if one campaign is affected.

## OutboxNotPublishing

**What:** payment tasks have waited in the outbox for over 2 minutes. The relay in the API cannot publish to NATS.

**Donors see:** nothing yet. Donations are accepted (`201`); payments do not start, so confirmations from the provider are delayed.

**Check:**
1. Is NATS up? `docker ps -f name=donations-nats`, `docker logs donations-nats --tail=50`
2. Relay errors: `kubectl -n donations logs deploy/api --since=10m | grep "outbox relay pass failed"`
3. Is the backlog growing? "Work waiting" on the **Donations: on-call engineer** dashboard.

**Do:**
- Bring NATS back (restart it, free its disk if full). The API reconnects on its own, however long the outage, and
  publishes the backlog within seconds; the alert clears.
- Do not restart the API "to be sure": it is not needed, and the backlog is safe in Postgres.

**Escalate:** if NATS does not come back in 15 minutes: payments are delayed for every donor, tell the NPO-facing team.

## PaymentQueueNotDraining

**What:** over 1,000 payment tasks have waited for 15 minutes. A campaign peak that drains does not trigger this.

**Donors see:** donation accepted, payment confirmation late.

**Check:**
1. Are workers taking tasks? `kubectl -n donations logs deploy/worker --since=10m | grep -E "paused|resumed|breaker"`.
   Paused means the circuit breaker is open: the provider is the problem (see below).
2. How many workers? `kubectl -n donations get deploy worker`
3. "Who pressed \"Donate\", and how it ended" on the business view: is the blue "still in progress" growing?

**Do:**
- Not paused, just slow: scale out, `kubectl -n donations scale deploy/worker --replicas=6`. One worker settles ~18 payments/s,
  workers scale almost linearly.
- Paused: follow [PaymentProviderUnavailable](#paymentproviderunavailable). More workers will not help.

**Escalate:** if the queue still grows after scaling out.

## NoPaymentWorkers

**What:** Prometheus sees no running worker for 2 minutes.

**Donors see:** donation accepted, no payment.

**Check:** `kubectl -n donations get pods -l app=worker`, `kubectl -n donations describe deploy worker`,
logs of the last crash: `kubectl -n donations logs deploy/worker --previous`.

**Do:** fix what keeps them down (crash loop after a release: `rollout undo`; pending pods: node capacity). Tasks wait in
the queue and are processed when workers return.

**Escalate:** if workers cannot be started in 15 minutes.

## DonationErrorBudgetBurn

Two alerts share this runbook. The SLO: 99.5% of donation requests over 30 days are answered without 5xx, so the error
budget is 0.5% of requests. The alerts fire on how fast that budget is being spent, not on a fixed error rate.

**What:**
- `DonationErrorBudgetBurnFast` (page): errors spend the budget at least 14.4 times faster than it allows over the last hour
  (and the last 5 minutes), or 6 times faster over 6 hours (and 30 minutes). At 14.4 times the month's budget is gone in two days.
- `DonationErrorBudgetBurnSlow` (ticket): over 0.5% of requests fail over 3 days (and 6 hours). Not an emergency, but the
  budget will not last the month.

**Donors see:** an error in the widget; the widget retries with the same key, so a retry is safe, but some donors give up.

**Check:**
1. Postgres: `docker ps -f name=donations-postgres`, `kubectl -n donations logs deploy/api --since=10m | grep -i error`.
   Almost every 5xx here is the database.
2. Pods: `kubectl -n donations get pods -l app=api`. Readiness does not follow the database, so pods stay ready and answer
   `503` during its outage; pods that are not ready are shutting down or failing to start.
3. A release? `kubectl -n donations rollout history deploy/api`
4. How much budget is left: the **Errors over 30 days** panel (the SLO allows 0.5%) on the **Donations: on-call engineer** dashboard.

**Do:** restore the database; `rollout undo` if it started with a release. No data repair is needed: a request either
committed the donation or did not, and the retry with the same key finishes the job. For the slow burn, find the steady
source of errors in the API log during working hours.

The page clears once the error ratio over the last 30 minutes falls under 3%, so it can stay on up to half an hour after
the cause is fixed; that is expected.

**Escalate:** the fast burn immediately if the database is down: donations are being turned away. If the month's budget is
spent, hold risky releases until it recovers; that is what the budget is for.

## PaymentProviderUnavailable

**What:** a worker's circuit breaker has not closed for 10 minutes: the provider keeps failing.

**Donors see:** donation accepted, payment `pending` until the provider is back. Nobody is charged twice.

**Check:**
1. "What did the provider do": `provider error` (5xx), `answer lost` (timeouts), `not called: breaker open`.
2. The provider's status page.
3. Worker log: `circuit breaker opened` with the last error.

**Do:**
- Wait for the provider; workers send one trial call every 30 seconds and resume on their own. Tasks wait in the queue,
  without spending retries.
- Do not raise timeouts or switch the breaker off: a hanging provider would then turn every donation into `unknown`.

**Escalate:** to the provider; tell the NPO-facing team if it lasts over 30 minutes.

## ProviderRecordsMismatch

**What:** every 5 minutes the worker reads the provider's report of the last 24 hours and compares it with our records.
`kind="charged_twice"`: one donation has two or more successful charges. `kind="charged_not_shown_paid"`: the provider charged
a donation that we show as `failed`, do not have, or have left `pending`/`unknown` for over 30 minutes.

**Donors see:** charged twice, or charged while the widget told them the payment did not go through. They will write to the NPO
or dispute the charge with their bank.

**Check:**
1. Which donations: `kubectl -n donations logs deploy/worker --since=30m | grep "disagree"` gives the counts; the provider's
   report (`curl 'localhost:8091/charges?since=…'` here, the provider's dashboard in a company) gives the charges.
2. What changed: `kubectl -n donations rollout history deploy/worker` and `deploy/api`. Both kinds come from code that sends a
   charge under a new idempotency key or settles a donation without asking the provider; a release is the usual cause.

**Do:** roll back the release if it started with one. Do not charge or refund by hand from this alert alone: confirm each
donation in the provider's dashboard, refund duplicate charges there, and correct the status of charged donations. The alert
stays on while the charges are in the 24-hour window; that is expected, the mismatch is real until it is resolved.

**Escalate:** immediately: this is donors' money. Tell the NPO's support team before donors start writing.

## PaymentRetriesExhausted

**What (ticket):** a payment task failed 15 times (about 40 minutes) and was dropped from the queue.

**Donors see:** their donation stays `pending` until reconciliation settles it.

**Check:** `kubectl -n donations logs deploy/worker --since=1h | grep "giving up"` for the idempotency key and the error.

**Do:** nothing urgent: reconciliation finds `pending` donations older than an hour, asks the provider, and settles or requeues them.
Find out why the task kept failing: a long outage explains it; a single key failing every time is a bug.

## ReconciliationSettlingTooMuch

**What (ticket):** reconciliation settled over 10% of donations in 30 minutes. It is the safety net; the main path
(worker and webhooks) should settle almost everything.

**Donors see:** nothing wrong, but their confirmation arrives minutes late.

**Check:**
1. Webhooks arriving? In Prometheus, `sum by (result) (rate(webhook_events_total[5m]))`; many `rejected` (bad signature): the webhook secret
   was rotated on one side only.
2. Many `unknown`? The provider is slow and answers are lost; see "answer lost" in "What the provider answers" on the **Donations: on-call engineer** dashboard.

**Do:** fix webhook delivery (endpoint reachable, secrets match). The donations themselves are fine: reconciliation settled them.
