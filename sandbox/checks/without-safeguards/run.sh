#!/usr/bin/env bash
# Runs the chaos check once per patch, each with one safeguard switched off,
# and counts the damage per donor. Puts the normal version back at the end.
# Usage: sandbox/checks/without-safeguards/run.sh [none | patch names...]   (~15 min each; none = as is)
set -uo pipefail
cd "$(dirname "$0")/../../.." || exit 1
D=sandbox/checks/without-safeguards
OUT=${OUT:-/tmp/without-safeguards}; mkdir -p "$OUT"
N=${N:-1000}
patches=("$@"); [ ${#patches[@]} -gt 0 ] || patches=(none 3-timeout-retried 2-no-api-idempotency 1-no-provider-key 4-no-webhooks-or-reconciliation all)
applied=""

restore() {
  [ -n "$applied" ] && git apply -R "$D/$applied.patch" && applied=""
  sandbox/app/up.sh >/dev/null 2>&1
}
trap 'restore; exit 1' INT TERM

wait_for_empty_queue() {  # leftovers of the previous run must not slow the next one
  for _ in $(seq 60); do
    q=$(curl -s 'localhost:9090/api/v1/query?query=sum(queue_pending_tasks)' | python3 -c 'import json,sys; r=json.load(sys.stdin)["data"]["result"]; print(int(float(r[0]["value"][1])) if r else -1)')
    [ "$q" = 0 ] && return; sleep 10
  done
  echo "queue not empty after 10 min: $q" >&2
}

for p in "${patches[@]}"; do
  echo "=== $p $(date +%H:%M:%S)"
  wait_for_empty_queue
  if [ "$p" != none ]; then
    git apply "$D/$p.patch" && applied=$p
    sandbox/app/up.sh >/dev/null 2>&1 && sleep 30   # old pods may still answer for a few seconds
  fi
  python3 sandbox/checks/chaos.py -n "$N" > "$OUT/$p.log" 2>&1
  prefix=$(grep -o 'keys chaos-[0-9]*-' "$OUT/$p.log" | cut -c6-)
  python3 "$D/count.py" "$prefix" | tee "$OUT/$p.json"
  if [ "$p" != none ]; then
    git apply -R "$D/$p.patch" && applied=""
    sandbox/app/up.sh >/dev/null 2>&1 && sleep 30
  fi
done
