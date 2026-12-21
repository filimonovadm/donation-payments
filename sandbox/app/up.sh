#!/usr/bin/env bash
# Build the image, load it into kind, install the chart. Run after a code change.
set -euo pipefail
cd "$(dirname "$0")/../.."

CLUSTER=donations
K="kubectl --context kind-$CLUSTER -n donations"

echo "--- image"
docker build -q -t donation-payments:dev . >/dev/null
kind load docker-image donation-payments:dev --name "$CLUSTER"

echo "--- Helm release"
helm upgrade --install donations deploy/helm/donation-payments --kube-context "kind-$CLUSTER" \
  -n donations --wait --timeout 5m >/dev/null
$K wait externalsecret/donation-secrets --for=condition=Ready --timeout=60s
# Same "dev" tag: restart to pick up the new image.
$K rollout restart deployment/api deployment/worker >/dev/null
for w in deployment/api deployment/worker; do
  $K rollout status "$w" --timeout=180s
done
$K get pods -o wide --sort-by=.spec.nodeName
