#!/usr/bin/env bash
# Layer 4: donation-payments in the cluster, with the Helm chart.
# Builds the image, loads it into kind, installs or upgrades the release.
# Safe to run again; run it after a code change.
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
# The tag stays "dev" and the Secret may have changed: restart to pick up both.
$K rollout restart deployment/api deployment/worker >/dev/null
for w in deployment/api deployment/worker; do
  $K rollout status "$w" --timeout=180s
done
$K get pods -o wide --sort-by=.spec.nodeName
