# Results

Every number here is produced by a script in this repository and can be re-run (see [Try it](../README.md#try-it)).
All of it runs on one laptop with a mock provider: the numbers show where the limits are and how the system scales, not production capacity.

## Chaos check: 1000 donations under failures

[`chaos.py`](../sandbox/checks/chaos.py) sends 1000 donations over a minute to a stack set up to fail, then checks the result
against the provider's own records.

![A chaos run on the business dashboard](images/chaos.gif)

*The run of this design on the business dashboard: the banner says what is broken at the moment, the counts come from the
database. The last frame compares it with the queue-only version.*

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

![Business view of a chaos run](images/grafana-chaos.png)

*The business dashboard after a shorter run (400 donations, same faults). The counts at the top come straight from the database:
every donation ended paid or declined by the bank, none is still in progress. While Postgres was down, presses got a "try again"
(503, red in "Were presses accepted?") and the widget retried with the same key, so no donor was charged twice. Many provider
answers were lost; the provider's notification confirmed those payments instead, which is why some donors waited over a minute.*

## Without the safeguards

The same chaos run, 1,000 donations, repeated six times: once as is, then with one payment safeguard switched off, then with
all of them off. Every version keeps the queue, the retries and the circuit breaker. Each change is a small patch in
[`without-safeguards/`](../sandbox/checks/without-safeguards); [`run.sh`](../sandbox/checks/without-safeguards/run.sh)
applies one, deploys it, runs the chaos check, counts the damage per donor and puts the normal version back.
[`count.py`](../sandbox/checks/without-safeguards/count.py) matches the provider's charges to our donations when the run ends,
10 minutes after the first donation. Each donation is a random amount from €1 to €100, about €50,000 per run.

| Switched off | Donors charged more than once | Paid, but shown as not paid | Left without a result |
|---|---|---|---|
| nothing: this design | 0 | 0 | 0 |
| API idempotency: every request is a new donation | 79 (€4,225 extra) | 0 | 0 |
| The idempotency key at the provider: each attempt sent as a new payment | 3 | 461 | 0 |
| Webhooks and reconciliation | 0 | 484 | 506 |
| `unknown`: a timeout is retried at once, with the same key | 0 | 0 | 0 |
| All of the above: the queue only | 383 (780 extra charges: €37,983 on top of the €49,647 these donors meant to give) | 39 | 359 |

What each row shows:

- **API idempotency** is what stops a donor's own repeat (a double click, a retry after a network error) from becoming a second
  donation and a second charge: 87 donors got two donations, 79 of them were charged twice.
- **The key at the provider** matters for more than the charge: it is how a lost answer is found again. Without it the
  worker's timeouts are settled by asking the provider about a key it never saw, and 461 donors who paid are shown as declined;
  each of them is likely to pay again. Only 3 were charged twice here because `unknown` stopped the blind retries.
- **Webhooks and reconciliation** are the only way a lost answer is ever settled: without them half of the donations stay
  `unknown` and 484 donors who paid never see it.
- **`unknown` on its own changed nothing here**: the mock provider is idempotent by key, so a retry with the same key cannot
  charge twice. It still matters with a real provider, which can answer a retry while the first attempt is in progress, or
  forget a key after a day; it also keeps the worker from retrying a payment it may already have made. This row is the
  honest limit of the comparison.
- **All of them together** do far more damage than any one: the blind retry with a new key turns every lost answer into
  another charge, and nothing settles the rest.

Half of the answers lost is far more than a real provider loses, but each lost answer costs the same: a possible second
charge or a paid donation shown as declined. To repeat the runs: `sandbox/checks/without-safeguards/run.sh` (about
15 minutes per run; names of patches as arguments run only those).

## Load: a 20× peak

[`donations.js`](../sandbox/checks/load/donations.js) (k6): 5 requests/s, then 100 requests/s for a minute; 10% of requests are repeated with the same key.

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

![Business view of the 20x peak](images/grafana-load.png)

*The 20× peak with one worker. Every press is accepted, with no errors. Payments queue up while the peak lasts and one worker
clears them at a steady ~18 per second (about 1,100 a minute), so the last donors wait about 6 minutes for the result; every one
of the 9,449 was paid.*

## Zone loss: drain a zone at the peak

[`zone-drain.sh`](../sandbox/checks/zone-drain.sh) runs the same k6 peak inside the cluster and runs `kubectl drain`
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
