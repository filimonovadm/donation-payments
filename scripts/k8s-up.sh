#!/usr/bin/env bash
# Brings the system up in a local kind cluster with three emulated zones.
# Safe to run again: it only creates what is missing and applies changes.
#
#   scripts/k8s-up.sh
#   kind delete cluster --name donations     # to remove it all
set -euo pipefail
cd "$(dirname "$0")/.."

CLUSTER=donations
K="kubectl --context kind-$CLUSTER"
METRICS_SERVER=https://github.com/kubernetes-sigs/metrics-server/releases/download/v0.8.0/components.yaml

if ! kind get clusters | grep -qx "$CLUSTER"; then
  kind create cluster --config deploy/kind/cluster.yaml
fi

echo "--- image"
docker build -q -t donation-payments:dev .
kind load docker-image donation-payments:dev --name "$CLUSTER"

echo "--- metrics-server (for the HPA)"
$K apply -f "$METRICS_SERVER" >/dev/null
# kind's kubelets use self-signed certificates.
if ! $K -n kube-system get deployment metrics-server -o jsonpath='{.spec.template.spec.containers[0].args}' | grep -q kubelet-insecure-tls; then
  $K -n kube-system patch deployment metrics-server --type=json \
    -p '[{"op":"add","path":"/spec/template/spec/containers/0/args/-","value":"--kubelet-insecure-tls"}]'
fi

echo "--- app (Helm chart deploy/helm/donation-payments)"
$K create namespace donations --dry-run=client -o yaml | $K apply -f - >/dev/null
# Postgres applies these on its first start (empty volume), as in compose.
# Helm cannot read files outside the chart, so the ConfigMap is made here.
$K -n donations create configmap migrations --from-file=migrations/ --dry-run=client -o yaml | $K apply -f -
helm upgrade --install donations deploy/helm/donation-payments --kube-context "kind-$CLUSTER" \
  -n donations -f deploy/helm/donation-payments/values-kind.yaml --wait --timeout 5m
# The image tag stays "dev": restart so pods pick up a rebuilt image.
$K -n donations rollout restart deployment/api deployment/worker statefulset/provider >/dev/null

for w in statefulset/postgres statefulset/nats statefulset/provider deployment/api deployment/worker; do
  $K -n donations rollout status "$w" --timeout=180s
done

echo
$K -n donations get pods -o wide --sort-by=.spec.nodeName
echo
echo "API:  $K -n donations port-forward svc/api 8180:8080   then http://localhost:8180"
