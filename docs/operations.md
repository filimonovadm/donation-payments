# Operations: knowing before donors do

For a fundraising platform the cost of a problem is counted in donations: a payment path quietly stuck through a campaign
evening loses money and trust. So monitoring is about donations and payments, not CPU or disk.

An agent in the cluster scrapes the API and the workers and sends the metrics to the central Prometheus outside it.
The SLI is the share of donations that succeeded (`donation_status_changes_total{status, source}`); `source` shows what settled
each one: the worker, a webhook or reconciliation. Grafana comes up with two dashboards:

| Dashboard | For | Shows |
|---|---|---|
| **Donations: business view** (home) | a fundraising or product team | five numbers (pressed "Donate", paid, declined, still in progress, time to the result; exact counts from the database), who pressed "Donate" over time and how each payment ended, whether presses were accepted, how long donors waited, how each payment was confirmed, what the payment provider did |
| **Donations: on-call engineer** | engineers on call | a strip with the signal of each alert against its threshold, green or red; below, the charts behind those alerts with each threshold drawn as a dashed line: success rate, work waiting, error budget and burn rate, provider answers, what settled donations, time to accept a donation against the 300 ms SLO, disagreements with the provider |

**What the service promises:**

| Promise to donors and the NPO | Target | How it is measured |
|---|---|---|
| A donation is accepted quickly | 95% of requests under 300 ms | `http_request_duration_seconds`; k6 fails the run above it |
| The donor learns the result soon | 95% within seconds at normal traffic; during a 20× peak, as long as the queue takes to drain (~1 min with 3 workers) | time from acceptance to `succeeded`/`failed` in the database (business dashboard) |
| A donation is accepted | 99.5% of requests over 30 days without 5xx; the other 0.5% is the error budget | `http_requests_total` by code; burn-rate alerts; budget panel on the **Donations: on-call engineer** dashboard; k6 threshold |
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
| `ProviderRecordsMismatch` | the provider's report and our records disagree: a donor charged twice, or charged and not shown as paid | page |
| `PaymentRetriesExhausted` | a payment ran out of retries; reconciliation will settle it | ticket |
| `ReconciliationSettlingTooMuch` | the safety net settles over 10% of donations: something goes missing | ticket |

Each alert links to its **[runbook](runbooks.md)** and has unit tests ([`alerts_test.yml`](../sandbox/infra/monitoring/alerts_test.yml),
`promtool`, in CI): it fires on its problem and stays quiet on the normal situation that looks like it, such as a peak that drains.

![An alert firing while the message queue is down](images/alert-firing.png)

*NATS stopped for four minutes. The API kept accepting donations into the outbox, `OutboxNotPublishing` fired after two minutes,
and when NATS came back the waiting donations were paid within seconds. This drill found two real bugs, both fixed: the NATS client
gave up reconnecting for good after two minutes, and the backlog gauge read 0 exactly while tasks piled up.*

## Checking our records against the provider's

Reconciliation asks the provider only about donations that are still open, so a mistake that settles a donation wrongly would
stay invisible. Every five minutes the worker also reads the provider's report of the last 24 hours (a settlement report; here
`GET /charges?since=`) and compares it with our records per donation:

- **charged twice**: two or more successful charges for one donation, a retry sent under a new key;
- **charged, not shown as paid**: the provider charged a donation that we show as `failed`, do not have, or have left open
  for over 30 minutes.

The counts are the `provider_mismatches{kind}` gauge, shown on the **Donations: on-call engineer** dashboard, and `ProviderRecordsMismatch`
pages when either stays above zero.
→ [`audit.go`](../internal/payment/audit.go)

**Drill.** The chaos check with the provider key switched off ([`1-no-provider-key.patch`](../sandbox/checks/without-safeguards/1-no-provider-key.patch)),
300 donations: the audit counted 3 donors charged twice and 140 charged but not shown as paid, exactly what the separate
per-donor count from the chaos check found, and the alert fired about seven minutes after the run started.

**What it cannot see.** If our API takes a repeated request for a new donation, the provider sees two donations, each charged
once; nothing in its report tells them apart. That mistake is prevented only by idempotency in the API and proven by its tests.
**Scale.** Each pass reads the whole 24-hour report and looks up every charged donation in one query: hundreds of rows here,
but about 8.6 million a day at a steady 100 donations a second. Every worker replica also runs the same pass. In production the
report is read page by page from a saved cursor, only new charges are compared, and one instance runs it (a CronJob or a
leader). A mismatch resolved by a refund would also need to be recorded as resolved. None of this is built here.

**[Postmortems](postmortems.md)**: seven problems the checks found, written up as incidents: cause, fix, lessons.
