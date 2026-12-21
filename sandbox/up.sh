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
