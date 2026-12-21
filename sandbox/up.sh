#!/usr/bin/env bash
# Brings everything up on one machine, layer by layer:
#   cluster/up.sh  kind cluster with three zones, platform pieces in it
#   infra/up.sh    services outside the cluster (infra/compose.yaml)
#   app/up.sh      donation-payments, with the Helm chart (deploy/helm)
# The cluster comes before the outside services only because they join its
# Docker network. Safe to run again. To stop it all:
#   kind delete cluster --name donations && docker compose -f sandbox/infra/compose.yaml down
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
