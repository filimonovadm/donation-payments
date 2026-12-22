# Operations: knowing before donors do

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
| A donation is accepted | 99.5% of requests over 30 days without 5xx; the other 0.5% is the error budget | `http_requests_total` by code; burn-rate alerts; budget panel on the Donations dashboard; k6 threshold |
| A charged donation is never lost or charged twice | 0, always | chaos check against the provider's records, in CI weekly |
| Every donation gets a final answer | nothing in progress for long | `queue_pending_tasks`, `outbox_backlog`, reconciliation |

**Alerts** ([`alerts.yml`](../sandbox/infra/monitoring/alerts.yml)): `page` means money is at risk now, `ticket` means look today, nothing is lost yet.

| Alert | What it means in plain words | Level |
|---|---|---|
| `DonationSuccessRateLow` | fewer than 90% of donations succeed (not raised on a quiet night with a handful) | page |
| `OutboxNotPublishing` | donations are accepted but payments do not start (queue down) | page |
| `PaymentQueueNotDraining` | over 1,000 payments have waited for 15 minutes; a peak that clears does not count | page |
| `NoPaymentWorkers` | nothing is processing payments | page |
| `DonationErrorBudgetBurnFast` | donation requests fail fast enough to spend the month's error budget in days | page |
| `DonationErrorBudgetBurnSlow` | a small steady error rate that would spend the month's budget | ticket |
| `PaymentProviderUnavailable` | the provider has been down for 10 minutes | page |
| `PaymentRetriesExhausted` | a payment ran out of retries; reconciliation will settle it | ticket |
| `ReconciliationSettlingTooMuch` | the safety net settles over 10% of donations: something goes missing | ticket |

Each alert links to its **[runbook](runbooks.md)** and has unit tests ([`alerts_test.yml`](../sandbox/infra/monitoring/alerts_test.yml),
`promtool`, in CI): it fires on its problem and stays quiet on the normal situation that looks like it, such as a peak that drains.

![An alert firing while the message queue is down](images/alert-firing.png)

*NATS stopped for four minutes. The API kept accepting donations into the outbox, `OutboxNotPublishing` fired after two minutes,
and when NATS came back the waiting donations were paid within seconds. This drill found two real bugs, both fixed: the NATS client
gave up reconnecting for good after two minutes, and the backlog gauge read 0 exactly while tasks piled up.*

**[Postmortems](postmortems.md)**: seven problems the checks found, written up as incidents: cause, fix, lessons.
