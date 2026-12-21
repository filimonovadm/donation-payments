# Results

Every number here is produced by a script in this repository and can be re-run (see [Try it](../README.md#try-it)).
All of it runs on one laptop with a mock provider: the numbers show where the limits are and how the system scales, not production capacity.

## Chaos check: 1000 donations under failures

[`chaos.py`](../sandbox/checks/chaos.py) sends 1000 donations over a minute to a stack set up to fail, then checks the result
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

Numbers from one run: 953 succeeded and 47 declined; client retries while Postgres was down were all answered with the original donation;
1,284 webhooks delivered, 284 duplicates dropped by `event_id`, those that hit the database outage delivered again;
everything settled within about 6 minutes.

The check was itself tested on a broken worker (one that treats a timeout as a decline). At first it passed, because the webhook
always arrived before the worker's timeout; delaying webhooks made it fail as it should.
It also found a design flaw: a worker with an open circuit breaker kept taking tasks and failing them, which burned retry attempts.
Pausing the consumer while the breaker is open cut retries from 8,086 to 361 in the same scenario.

![Business view of a chaos run](images/grafana-chaos.png)

*The business dashboard after a shorter run (400 donations, same faults). The counts at the top come straight from the database:
every donation ended succeeded or declined, none is still in progress. While Postgres was down, requests got a "try again" (503)
within 3 seconds (orange; bottom panel) and the widget retried with the same key, so no donor was charged twice. Lost provider
answers show in the payment result time: those donations waited for a late webhook or reconciliation.*

## Without the safeguards

The same chaos run against a version that keeps the queue, the retries and the circuit breaker but has none of the payment
safeguards. Four changes, made on a throwaway branch:

- the API treats every request as a new donation (the `Idempotency-Key` is not used to find a repeat);
- the worker sends each attempt to the provider without an idempotency key;
- a provider timeout is retried at once instead of becoming `unknown`;
- reconciliation is off, so webhooks and the provider's records settle nothing.

Run once, on the same sandbox; counted per donor by matching the provider's charges to our donations. 1,000 donors, each giving a random amount from €1 to €100, €49,542 in all; the same faults as above:

| | Queue only | This design |
|---|---|---|
| Donation records | 1,110 (110 donors got two, from their own retries) | 1,000 |
| Donors charged more than once | 340 | 0 |
| Extra charges / amount on top of the €49,542 donated | 670 / €33,215 (+67%) | 0 |
| Charged, but not shown as paid | 28 | 0 |
| Without a final result after 10 minutes | 456 (208 never charged) | 0 |

The counts are taken when the run ended, 10 minutes after the first donation.

Most of the damage comes from the lost answers: the naive worker retries a timeout as a new payment, and the provider,
which charged the first one, charges again. Real providers lose far fewer answers than half, but each one costs the same.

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

*The 20× peak with one worker. Every donation is accepted in about 5 ms throughout. Payments pile up while the
peak lasts (~7,000 in progress) and one worker clears them at a steady ~18 per second, so the last donors wait about
6 minutes for the result; every one of the 9,449 succeeded.*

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
