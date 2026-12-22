#!/usr/bin/env bash
# cluster, then infra (it joins the cluster's Docker network), then app. Re-runnable.
# Stop: kind delete cluster --name donations && docker compose -f sandbox/infra/compose.yaml down
set -euo pipefail
cd "$(dirname "$0")"

./cluster/up.sh
./infra/up.sh
./app/up.sh

cat <<'URLS'

API         http://localhost:8080
Grafana     http://localhost:3000
Prometheus  http://localhost:9090
Vault UI    http://localhost:8200   (token: VAULT_ROOT_TOKEN in sandbox/infra/.env)
URLS

# One donation end to end, so whoever ran this knows the system works, not just that it started.
key="sandbox-check-$(date +%s)"
body='{"amount_minor":500,"currency":"EUR","campaign_id":"sandbox-check"}'
field() { python3 -c "import json,sys; print(json.load(sys.stdin)['$1'])" 2>/dev/null; }
id="" status="" start=$(date +%s)
for _ in $(seq 30); do
  id=$(curl -s -X POST localhost:8080/donations -H "Idempotency-Key: $key" \
    -H 'Content-Type: application/json' -d "$body" | field id) && break
  sleep 1
done
for _ in $(seq 60); do
  [ -n "$id" ] || break
  status=$(curl -s "localhost:8080/donations/$id" | field status)
  case "$status" in succeeded|failed) break ;; esac
  sleep 1
done
echo
case "$status" in
  succeeded|failed)
    [ "$status" = succeeded ] && result=paid || result="declined by the bank"
    echo "✅ Ready. A test donation went through: accepted, then $result in $(( $(date +%s) - start )) s."
    echo "   Next: python3 sandbox/checks/chaos.py -n 300   (about 2 minutes)" ;;
  *)
    if [ -n "$id" ]; then
      echo "❌ Not ready: a test donation was accepted but not finished within a minute (status: ${status:-none})."
    else
      echo "❌ Not ready: the API did not accept a test donation."
    fi
    echo "   Look at: kubectl --context kind-donations -n donations get pods"
    exit 1 ;;
esac
