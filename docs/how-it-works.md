# How the payment path handles failures

What the system does when a step of a donation fails, and where each safeguard is proven. The step numbers refer to the
diagram [Life of one donation](../README.md#life-of-one-donation) in the README.

## When a step fails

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

## Each risk and its proof

| What can happen | What protects the donor | Proof |
|---|---|---|
| The donor clicks twice, or the network repeats the request | One donation per `Idempotency-Key`; the same key goes to the provider, so a repeat is never a second charge | 50 parallel requests with one key make one donation ([test](../internal/donation/postgres_test.go)); [chaos run](results.md#chaos-check-1000-donations-under-failures): 0 double charges |
| The service crashes or the queue is down right after a donation is accepted | The donation and its payment task are saved in one transaction and sent on once the queue is back | [outbox tests](../internal/donation/postgres_test.go); [queue outage drill](operations.md): paid within seconds after recovery |
| The provider charged the card, but its answer got lost | The donation is marked "unknown" instead of being charged again; the provider's webhook or a reconciliation check settles it | [chaos run](results.md#chaos-check-1000-donations-under-failures) with half the answers lost: every status matches the provider's records |
| The provider is down | Payments wait in the queue and retry with growing pauses; calls stop while it is down, so it is not flooded when it comes back | [breaker tests](../internal/payment/breaker_test.go); chaos run: nothing left in progress |
| A forged or repeated webhook | Webhooks are signed; each event is applied once | [signature tests](../internal/webhook/signature_test.go); chaos run: duplicate webhooks dropped |
| A campaign brings a 20× peak | The API only saves the donation and answers; payments queue up and workers catch up | [load test](results.md#load-a-20-peak): 0 errors, p95 under 4 ms |
| A deploy, or the loss of a whole availability zone | One copy per zone, taken out one at a time, finishing requests in flight | [zone drain at the peak](results.md#zone-loss-drain-a-zone-at-the-peak): 0 failed requests out of ~10,400 |

## Trade-offs

- Delivery is at-least-once at every hop, so exactly-once comes from removing duplicates: the unique index, JetStream's
  2-minute dedup window, the provider's idempotency key and the webhook `event_id`.
- A timeout becomes `unknown` and is not retried. A retry with the same key would be safe at a well-behaved provider, but
  the system asks the provider instead. Reconciliation waits 5 minutes before asking, so a charge still in progress is not read as "no charge".
- The relay that moves tasks from the outbox to the queue runs inside the API. There is less to deploy and it scales with
  the API, and `FOR UPDATE SKIP LOCKED` keeps replicas from taking the same rows; under heavy load it shares CPU with requests.
- Each worker replica has its own circuit breaker; a shared one would need Redis or a service mesh. It opens after
  5 failures in a row, which with 50% timeouts happens often; a failure rate over a time window would be smoother.
- Migrations run on the first start of an empty database. On an existing one, new files in `migrations/` are applied by hand
  (`docker exec -i donations-postgres psql -U donation -d donation < migrations/00N_*.sql`). A real deployment needs a migration tool.
