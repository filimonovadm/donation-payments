# Postmortems

Problems found by the chaos check, the zone drain, live failure drills and dashboard reviews, written up the way an incident
would be: blameless, with the cause, the fix and what changed so it does not happen again. All of them were caught by these
checks on the local stack or in CI, before any donor was affected; the "impact" is what would have happened in production.

| # | What broke | Found by | Fixed in |
|---|---|---|---|
| 1 | [Payments stopped for good after a NATS outage longer than two minutes](#1-payments-stopped-for-good-after-a-nats-outage-longer-than-two-minutes) | live drill of a new alert | `fc1f8b0`, `82057da` |
| 2 | [Circuit breaker turned a provider outage into 8,000 retries](#2-circuit-breaker-turned-a-provider-outage-into-8000-retries) | chaos check, 1,000 donations | `645ebda` |
| 3 | [A routine deploy put two of three API pods in one zone](#3-a-routine-deploy-put-two-of-three-api-pods-in-one-zone) | zone drain preparation | `7ea9a56` |
| 4 | [The chaos check could not catch the bug it was written for](#4-the-chaos-check-could-not-catch-the-bug-it-was-written-for) | breaking the worker on purpose | `99a51b1`, `2149f39` |
| 5 | [The dashboard showed 29 donations lost that were not](#5-the-dashboard-showed-29-donations-lost-that-were-not) | reviewing a load test | `5b3892c` |
| 6 | [Donors waited 10 seconds while the database was down](#6-donors-waited-10-seconds-while-the-database-was-down) | a new dashboard panel during a chaos run | `9706824` |
| 7 | [A database outage was invisible to the error budget](#7-a-database-outage-was-invisible-to-the-error-budget) | live drill of the burn-rate alerts | `1148351` |

---

## 1. Payments stopped for good after a NATS outage longer than two minutes

**Summary.** When NATS was down for more than about two minutes, the API stopped publishing payment tasks permanently. NATS came
back, but donations kept waiting in the outbox until someone restarted the API. The alert meant to catch the outage was late too.

**Impact (had it reached production).** Donations still accepted, but no payment would start after any NATS outage over two minutes,
until a manual restart. No money lost or charged twice: the tasks were safe in Postgres.

**Detection.** A drill for the new `OutboxNotPublishing` alert: stop NATS, send five donations, watch. The alert went only to `pending`,
and after NATS was started again the five donations stayed `pending`. The API log repeated `nats: connection closed` twice a second.

**Root cause.**
1. The NATS Go client retries a lost connection 60 times, two seconds apart, then **closes the connection for good**.
   Our code relied on "the client reconnects on its own", which is true only within that budget.
2. The `outbox_backlog` gauge was counted with the relay pass's context. While NATS hung, the publish used up the pass's
   10-second timeout, the count failed with it, and the gauge kept its old value, 0, exactly while tasks piled up.

**Fix.** Reconnect without a limit (`nats.MaxReconnects(-1)`), with a test that fails on the default. The backlog count got its own
2-second timeout.

**Verified.** NATS down for four minutes: donations accepted, the alert fired after two minutes, and within seconds of NATS coming
back the twelve waiting donations were paid and the alert cleared.

**Lessons.**
- Library defaults are part of the design. "Reconnects automatically" needs a number next to it.
- A metric that fails during the very failure it measures is worse than no metric: it says everything is fine.
- Alerts need a live drill, not only unit tests: the rule was correct, the signal feeding it was not.

## 2. Circuit breaker turned a provider outage into 8,000 retries

**Summary.** With the provider losing half of its answers, every check passed, but the last donations took 7–9 minutes to settle
and the workers made 8,086 retries for 1,000 donations.

**Impact.** Slow settlement during provider trouble, and load on the provider exactly when it was struggling. No double charges, nothing lost.

**Detection.** The chaos check: 1,000 donations, 50% provider timeouts, four workers. The log summary showed the breaker opening
34 times and reconciliation requeueing 488 tasks.

**Root cause.** While the breaker was open, workers kept taking tasks from the queue only to refuse them at once. Each refusal
counted as a delivery attempt, so backoff grew to its 5-minute ceiling for tasks that had never reached the provider,
and some ran out of patience and fell through to reconciliation.

**Fix.** While the breaker is open the worker stops fetching; tasks wait in the queue without spending attempts.
The breaker reports "open" only until its open time ends, so the next task becomes the trial call.

**Verified.** Same chaos run: 361 retries instead of 8,086. Time to settle the last donation did **not** change (~458 s).

**Lessons.**
- Fixing the retries did not fix what users feel: the limit is the breaker itself, which opens after five failures in a row and,
  at 50% timeouts, is open most of the time. Measure the number users care about, not the one that is easy to improve.
- Follow-up (open): open the breaker on an error rate over a window rather than N failures in a row.

## 3. A routine deploy put two of three API pods in one zone

**Summary.** After a rolling update, two of the three API pods were scheduled into the same zone, despite a spread constraint
of one per zone.

**Impact (had it reached production).** Losing that zone would take two thirds of the API at once instead of one third,
and the PDB could not prevent it: a zone outage is not a voluntary eviction.

**Detection.** Preparing the zone drain check: after `rollout restart`, listing pods with their nodes showed the skew.

**Root cause.** `topologySpreadConstraints` counts every pod that matches the selector, including the old ReplicaSet's pods
that are about to terminate. The new pods were placed around pods that disappeared seconds later.
Two related traps showed up in the same work: a cordoned node still counted as a zone to fill, so with `DoNotSchedule` an evicted
pod would wait in `Pending` for a zone it could never use; and after `uncordon`, the scheduler never moves running pods back.

**Fix.** `matchLabelKeys: [pod-template-hash]` (count only pods of the same revision), `nodeTaintsPolicy: Honor`
(ignore cordoned nodes), and the drain script restarts the deployments first so every zone starts with one pod.

**Verified.** Three zone drains at the 20× peak: 0 failed requests out of ~10,400. Breaking it on purpose (one API replica, no PDB):
64.5% of requests failed.

**Lessons.** Check placement after a deploy, not only after the first apply. The drain script prints pods per node and refuses
to run if the zone it is about to drain has no API or worker pod: draining an empty zone would prove nothing.

## 4. The chaos check could not catch the bug it was written for

**Summary.** A worker deliberately broken to mark provider timeouts as `failed` (a donor charged but shown as failed) passed
every chaos check.

**Impact.** A false sense of safety: the most dangerous payment bug would have shipped with a green check.

**Detection.** Breaking the code on purpose to confirm the check goes red. It stayed green.

**Root cause.** The mock provider sent its webhook immediately after charging, always before the worker's timeout. The path
"timeout → `unknown` → late webhook or reconciliation" never ran, so there was nothing for the broken code to get wrong.

**Fix.** The mock provider can hold webhooks back (`MOCK_WEBHOOK_DELAY`); the chaos check uses 2 seconds, longer than the
worker's timeout under chaos.

**Verified.** The same broken worker now fails with `FAIL no failed donation that was charged`; the real worker passes.

**Lessons.** A check that has never failed proves nothing. Every safeguard and every check in this repo is broken once on purpose.

## 5. The dashboard showed 29 donations lost that were not

**Summary.** A business dashboard built from Prometheus showed 9,479 donations received and 9,450 succeeded, with none declined
and none in progress: 29 donations apparently gone.

**Impact.** Wrong numbers in front of a non-technical audience lead to a false incident, or worse, teach people to ignore the dashboard.

**Detection.** Reviewing the dashboard against the load test's own count of requests.

**Root cause.** `increase()` over a time range extrapolates at the edges of the range; it is an estimate, fine for rates and alerts,
wrong for "how many exactly".

**Fix.** Business counts are queried from the donations table through a Postgres data source; Prometheus is kept for rates,
latency and alerts.

**Verified.** 9,449 received, 9,449 succeeded, 0 in progress; stopping the worker makes "Still in progress" go to 1 and back.

**Lessons.** Use exact sources for numbers people will act on; label estimates as estimates.

## 6. Donors waited 10 seconds while the database was down

**Summary.** With Postgres stopped for 10 seconds, donation requests hung until the client gave up (about 10 s) instead of
getting a quick "try again".

**Impact (had it reached production).** During a database failover every donor would stare at a spinner for as long as their
browser allowed, and many would leave. No double charges: a retry uses the same key.

**Detection.** A new panel, the time to accept a donation, on a chaos run: its p95 was 7.8 s where earlier runs showed milliseconds.

**Root cause.** Nothing limited how long a request waits for the database. Earlier the API ran next to Postgres in Docker Compose,
where a stopped container's name stops resolving and the connection fails at once. In the cluster the address stays and a stopped
host does not refuse connections, so the wait lasted until the client's own timeout.

**Fix.** Every database call in the API gets 3 s; on timeout the answer is 503 with `Retry-After`. The connection string sets
`connect_timeout=2`. A test with a database that never answers fails without either.

**Verified.** Same chaos run: 29 quick 503s retried by the widget with the same key, acceptance p95 3.5 s instead of 7.8 s,
all 7 checks pass.

**Lessons.** Every call over the network needs a time limit of its own; how a dependency fails depends on the network around it,
so moving a service is a reason to repeat its failure drills.

## 7. A database outage was invisible to the error budget

**Summary.** With Postgres stopped for four minutes under steady traffic, the API's error ratio stayed near 1% and the new
burn-rate alert did not fire. Almost every donor got an error in that time.

**Impact (had it reached production).** A long database outage in the middle of a campaign would page nobody through the
API's alerts; the error budget would show the month as healthy.

**Detection.** A drill for the new error budget alerts: two requests a second, Postgres stopped for four minutes.

**Root cause.** The readiness probe pinged the database. With the database down every API pod failed readiness at once,
the Service had no endpoints left, and clients got refused connections. Those requests never reached the API, so its
metrics, and every alert built on them, could not see them.

**Fix.** Readiness no longer depends on the database; it fails only while a pod is shutting down. During an outage each
request already gets a fast `503` with `Retry-After` (postmortem 6), which donors' widgets retry and the SLI counts.
A test with a database that never answers fails if readiness checks it again.

**Verified.** Same drill: all three pods stayed in the Service, the 5-minute error ratio rose to about 80%, the fast-burn
page fired about 2.5 minutes into the outage; after the database came back all 2,146 drill donations succeeded.

**Lessons.** A readiness probe should fail for what is wrong with this pod, not for a dependency every pod shares: a shared
failure empties the Service at once. And an SLI measured by the server cannot see requests that never reach it; in a
company it is also measured at the load balancer.
