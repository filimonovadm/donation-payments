#!/usr/bin/env python3
"""Chaos check: many donations under a faulty provider and broken services.

Sends N donations while the mock provider times out, fails and sends
duplicate webhooks, stops the workers and the database in the middle,
waits until every donation is settled and then checks that:

  - every idempotency key became exactly one donation, and repeats of a
    request returned that same donation;
  - no donation is left pending or unknown, no task is left in the outbox;
  - our statuses match the provider's records: a succeeded donation has a
    succeeded charge, a failed one has no succeeded charge.

Run after sandbox/up.sh:  python3 sandbox/checks/chaos.py
The workers run in the kind cluster (kubectl), Postgres and the provider
outside it (docker compose). Everything is put back into its normal
settings at the end. Standard library only.
"""

import argparse
import concurrent.futures
import json
import os
import random
import subprocess
import sys
import threading
import time
import urllib.error
import urllib.request

API = "http://localhost:8080"
PROVIDER = "http://localhost:8091"

PROVIDER_CHAOS = {
    "MOCK_TIMEOUT_RATE": "0.5",  # charge made, answer held: our call times out
    "MOCK_ERROR_RATE": "0.1",  # 503 before charging
    "MOCK_DECLINE_RATE": "0.05",
    "MOCK_WEBHOOK_DUP_RATE": "0.3",
    # Without the delay the webhook always beats our timeout and the
    # unknown path goes untested.
    "MOCK_WEBHOOK_DELAY": "2s",
    "MOCK_HANG_FOR": "2s",
}
WORKER_CHAOS = {
    "CHARGE_TIMEOUT": "500ms",
    "UNKNOWN_AFTER": "15s",
    "RECONCILE_INTERVAL": "5s",
    # Longer than the dedup window (2 min), or a requeue is dropped.
    "PENDING_AFTER": "3m",
}
WORKERS = 4         # during the run
VERDICT = []  # set by main, printed after the cleanup
NORMAL_WORKERS = 3  # the chart's default, put back at the end

KUBECTL = ["kubectl", "--context", "kind-donations", "-n", "donations"]
COMPOSE = ["docker", "compose", "-f", os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "infra", "compose.yaml")]


def stop_workers():
    kubectl(["scale", "deployment/worker", "--replicas=0"])


def start_workers():
    kubectl(["scale", "deployment/worker", f"--replicas={WORKERS}"])


def stop_postgres():
    compose(["stop", "postgres"])


def start_postgres():
    compose(["start", "postgres"])


# (seconds after the start of sending, what to do)
TIMELINE = [
    (15, stop_workers),
    (30, start_workers),
    (40, stop_postgres),
    (50, start_postgres),
]


def log(msg):
    print(time.strftime("%H:%M:%S"), msg, flush=True)


def compose(args, env=None):
    subprocess.run([*COMPOSE, *args], check=True, env=env,
                   stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)


def kubectl(args):
    subprocess.run([*KUBECTL, *args], check=True,
                   stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)


def sql(query):
    """Runs a query in the stack's database; returns rows as lists of strings."""
    out = subprocess.run(
        [*COMPOSE, "exec", "-T", "postgres", "psql", "-U", "donation",
         "-d", "donation", "-tA", "-F", "|", "-c", query],
        check=True, capture_output=True, text=True).stdout
    return [line.split("|") for line in out.splitlines() if line]


def log_summary(app, since):
    """Counts log messages since a time: what the run went through. For the
    app pods only the ones still running: stopped pods take their logs along."""
    if app == "provider":
        cmd = [*COMPOSE, "logs", "--no-log-prefix", "--since", since, "provider"]
    else:
        cmd = [*KUBECTL, "logs", "-l", f"app={app}", "--since-time", since,
               "--tail=-1", "--max-log-requests=10"]
    out = subprocess.run(cmd, capture_output=True, text=True).stdout
    counts = {}
    for line in out.splitlines():
        try:
            msg = json.loads(line).get("msg", "")
        except ValueError:
            continue
        counts[msg] = counts.get(msg, 0) + 1
    return dict(sorted(counts.items(), key=lambda kv: -kv[1]))


def http(method, url, body=None, headers=None):
    """Returns (status, headers, parsed JSON or None); status 0 = no connection."""
    data = json.dumps(body).encode() if body is not None else None
    req = urllib.request.Request(url, data=data, method=method, headers=headers or {})
    try:
        with urllib.request.urlopen(req, timeout=10) as resp:
            return resp.status, resp.headers, json.load(resp)
    except urllib.error.HTTPError as e:
        return e.code, e.headers, None
    except (urllib.error.URLError, OSError):
        return 0, {}, None


def donate(key, amount):
    """Sends one donation like a careful client: on 5xx or no connection it
    repeats the same request with the same key until it gets an answer.
    Returns (donation id, number of attempts)."""
    body = {"amount_minor": amount, "currency": "EUR", "campaign_id": "chaos"}
    headers = {"Idempotency-Key": key, "Content-Type": "application/json"}
    for attempt in range(1, 300):
        status, _, d = http("POST", API + "/donations", body, headers)
        if status in (200, 201):
            return d["id"], attempt
        if status not in (0, 500, 502, 503):
            raise RuntimeError(f"{key}: unexpected status {status}")
        time.sleep(0.5)
    raise RuntimeError(f"{key}: no answer after many attempts")


def run_timeline(start, stop_event):
    for at, args in TIMELINE:
        while time.time() - start < at:
            if stop_event.wait(0.2):
                return
        log("chaos: " + args.__name__.replace("_", " "))
        args()


def main():
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    ap.add_argument("-n", type=int, default=1000, help="number of donations")
    ap.add_argument("--duration", type=float, default=60, help="seconds to spread them over")
    ap.add_argument("--settle-timeout", type=float, default=600, help="seconds to wait for all to settle")
    args = ap.parse_args()

    run = time.strftime("%Y%m%d%H%M%S")
    prefix = f"chaos-{run}-"
    normal_env = {k: v for k, v in os.environ.items() if k not in PROVIDER_CHAOS}
    chaos_env = {**normal_env, **PROVIDER_CHAOS}

    since = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())
    try:
        log(f"chaos settings, {WORKERS} workers: {PROVIDER_CHAOS} {WORKER_CHAOS}")
        compose(["up", "-d", "provider"], env=chaos_env)
        kubectl(["set", "env", "deployment/worker", *[f"{k}={v}" for k, v in WORKER_CHAOS.items()]])
        kubectl(["scale", "deployment/worker", f"--replicas={WORKERS}"])
        kubectl(["rollout", "status", "deployment/worker", "--timeout=180s"])
        time.sleep(5)

        # --- send ---
        log(f"sending {args.n} donations over {args.duration:.0f}s, keys {prefix}*")
        start = time.time()
        stop_timeline = threading.Event()
        timeline = threading.Thread(target=run_timeline, args=(start, stop_timeline))
        timeline.start()

        ids, attempts, replay_mismatch = {}, 0, 0

        def one(i):
            time.sleep(max(0, start + i * args.duration / args.n - time.time()))
            key, amount = f"{prefix}{i}", random.randint(100, 10000)
            d_id, n = donate(key, amount)
            # 10% of clients retry: must get the same donation.
            if random.random() < 0.1:
                again, _ = donate(key, amount)
                return key, d_id, n, again != d_id
            return key, d_id, n, False

        with concurrent.futures.ThreadPoolExecutor(max_workers=50) as pool:
            for key, d_id, n, mismatch in pool.map(one, range(args.n)):
                ids[key] = d_id
                attempts += n
                replay_mismatch += mismatch
        log(f"sent: {len(ids)} donations, {attempts - len(ids)} client retries")
        stop_timeline.set()
        timeline.join()
        # Whatever the timeline did not get to, bring everything back up.
        start_postgres()
        start_workers()

        # --- wait until settled ---
        deadline = time.time() + args.settle_timeout
        while True:
            try:
                counts = dict(sql(f"SELECT status, count(*) FROM donations "
                                  f"WHERE idempotency_key LIKE '{prefix}%' GROUP BY 1"))
                outbox = int(sql(f"SELECT count(*) FROM outbox WHERE published_at IS NULL "
                                 f"AND idempotency_key LIKE '{prefix}%'")[0][0])
            except subprocess.CalledProcessError:
                counts, outbox = {"?": "database not ready"}, -1
            open_ = int(counts.get("pending", 0)) + int(counts.get("unknown", 0))
            log(f"statuses {counts}, outbox waiting {outbox}")
            if open_ == 0 and outbox == 0 and "?" not in counts:
                break
            if time.time() > deadline:
                log("settle timeout")
                break
            time.sleep(5)
        settle_seconds = time.time() - start

        # --- check ---
        rows = sql(f"SELECT idempotency_key, id, status FROM donations WHERE idempotency_key LIKE '{prefix}%'")
        ours = {key: (d_id, status) for key, d_id, status in rows}
        _, _, charges = http("GET", PROVIDER + "/charges")
        theirs = {c["key"]: c for c in charges or [] if c["key"].startswith(prefix)}
        events = int(sql(f"SELECT count(*) FROM provider_events WHERE idempotency_key LIKE '{prefix}%'")[0][0])

        paid_but_failed = [k for k, (_, st) in ours.items()
                           if st == "failed" and theirs.get(k, {}).get("status") == "succeeded"]
        succeeded_unpaid = [k for k, (_, st) in ours.items()
                            if st == "succeeded" and theirs.get(k, {}).get("status") != "succeeded"]
        checks = [
            ("every key is one donation", len(ours) == args.n and all(ours[k][0] == ids[k] for k in ids)),
            ("repeated requests got the same donation", replay_mismatch == 0),
            ("nothing left pending or unknown", all(st in ("succeeded", "failed") for _, st in ours.values())),
            ("outbox empty", outbox == 0),
            ("no charge without a donation", set(theirs) <= set(ours)),
            ("no succeeded donation without a charge", not succeeded_unpaid),
            ("no failed donation that was charged", not paid_but_failed),
        ]

        statuses = {}
        for _, st in ours.values():
            statuses[st] = statuses.get(st, 0) + 1
        print()
        print(f"donations: {len(ours)}  statuses: {statuses}  client retries: {attempts - len(ids)}")
        print(f"provider charges: {len(theirs)}  webhook events stored: {events}")
        print(f"settled {settle_seconds:.0f}s after the first request")
        # Before workers are scaled back: their logs go with them.
        for service in ("worker", "api", "provider"):
            print(f"{service} log: {log_summary(service, since)}")
        print()
        for name, ok in checks:
            print(("PASS " if ok else "FAIL ") + name)
        if succeeded_unpaid or paid_but_failed:
            print("examples:", (succeeded_unpaid + paid_but_failed)[:5])
        failed = [name for name, ok in checks if not ok]
        if failed:
            VERDICT.append(f"❌ {len(failed)} of {len(checks)} checks failed: {'; '.join(failed)}.")
            return 1
        VERDICT.append(
            f"✅ All {len(checks)} checks passed: {len(ours)} donations, none charged twice, none lost; "
            f"{statuses.get('succeeded', 0)} paid, {statuses.get('failed', 0)} declined by the bank.\n"
            "   See it on the business view in Grafana.")
        return 0
    finally:
        log(f"back to normal settings, {NORMAL_WORKERS} workers")
        compose(["start", "postgres"], env=normal_env)
        compose(["up", "-d", "provider"], env=normal_env)
        kubectl(["set", "env", "deployment/worker", *[f"{k}-" for k in WORKER_CHAOS]])
        kubectl(["scale", "deployment/worker", f"--replicas={NORMAL_WORKERS}"])


if __name__ == "__main__":
    code = main()
    # Last line on purpose: the verdict a viewer looks for.
    print()
    print(VERDICT[0] if VERDICT else "❌ The run did not finish; see the output above.")
    sys.exit(code)
