#!/usr/bin/env bash
# Drains one zone of the kind cluster under a 20x load peak and checks that
# no request failed and no donation was lost. Run sandbox/up.sh first.
#
#   sandbox/checks/zone-drain.sh [zone]      # default zone-a
set -euo pipefail
cd "$(dirname "$0")/../.."

ZONE=${1:-zone-a}
K="kubectl --context kind-donations"
NS="$K -n donations"
DRAIN_AFTER=75   # seconds into the k6 run: on the way up to the peak

node=$($K get nodes -l "topology.kubernetes.io/zone=$ZONE" -o jsonpath='{.items[0].metadata.name}')
# The database is outside the cluster (sandbox/infra/compose.yaml): draining a zone cannot touch it.
sql() { docker exec donations-postgres psql -U donation -d donation -tAc "$1"; }
placement() { $NS get pods -l 'app in (api,worker)' --field-selector=status.phase=Running \
  -o custom-columns=APP:.metadata.labels.app,NODE:.spec.nodeName --no-headers | sort | uniq -c; }

# The scheduler never moves running pods: after an earlier drain and
# uncordon the zone may be empty. A restart spreads them one per zone again.
echo "--- spreading api and worker over all zones"
$NS rollout restart deployment/api deployment/worker >/dev/null
$NS rollout status deployment/api --timeout=180s >/dev/null
$NS rollout status deployment/worker --timeout=180s >/dev/null
sleep 10   # let the old pods finish terminating

echo "--- before: pods per node ($ZONE is $node)"
placement
for app in api worker; do
  n=$($NS get pods -l "app=$app" --field-selector="spec.nodeName=$node,status.phase=Running" --no-headers | wc -l)
  if [ "$n" -eq 0 ]; then
    echo "no $app pod in $ZONE: draining it would prove nothing"; exit 1
  fi
done

kind load docker-image grafana/k6:1.2.3 --name donations >/dev/null 2>&1 || true
$NS create configmap k6-script --from-file=sandbox/checks/load/donations.js --dry-run=client -o yaml | $NS apply -f - >/dev/null
$NS delete job k6-load --ignore-not-found >/dev/null
start=$(sql "SELECT now()")
$K apply -f sandbox/checks/k6-job.yaml >/dev/null
echo "--- k6 started, draining $ZONE in ${DRAIN_AFTER}s"

sleep "$DRAIN_AFTER"
echo "--- $(date +%T) kubectl drain $node"
$K drain "$node" --ignore-daemonsets --delete-emptydir-data --timeout=120s 2>&1 | grep -E "evicting|drained|error" || true
echo "--- $(date +%T) drained; pods now"
placement

$NS wait --for=condition=complete --timeout=300s job/k6-load >/dev/null 2>&1 || true
echo "--- k6 result"
$NS logs job/k6-load | grep -E "✓|✗|http_req_failed\.|iterations\.\.|p\(95\)=" | grep -v expected_response | head -12
# "^ *iterations": not dropped_iterations, which k6 prints too.
iterations=$($NS logs job/k6-load | awk '/^ *iterations\.\./ {print $2}')
k6_ok=$($NS get job k6-load -o jsonpath='{.status.succeeded}')

echo "--- waiting for the workers to settle everything"
for _ in $(seq 1 90); do
  open=$(sql "SELECT count(*) FROM donations WHERE created_at >= '$start' AND status IN ('pending','unknown')")
  [ "$open" = 0 ] && break
  sleep 5
done
total=$(sql "SELECT count(*) FROM donations WHERE created_at >= '$start'")
statuses=$(sql "SELECT string_agg(status || '=' || n, ' ') FROM (SELECT status, count(*) n FROM donations WHERE created_at >= '$start' GROUP BY 1) s")

echo "--- $(date +%T) uncordon $node"
$K uncordon "$node" >/dev/null

echo
echo "k6 iterations: $iterations   donations stored: $total   statuses: $statuses"
fail=0
[ "$k6_ok" = 1 ] && echo "PASS k6 thresholds (errors < 1%, p95 < 300 ms, replays)" || { echo "FAIL k6 thresholds"; fail=1; }
[ "$total" = "$iterations" ] && echo "PASS every request is one stored donation" || { echo "FAIL $iterations requests, $total donations"; fail=1; }
[ "$open" = 0 ] && echo "PASS nothing left pending or unknown" || { echo "FAIL $open donations still open"; fail=1; }
exit $fail
