#!/usr/bin/env bash
# kind with three zones, metrics-server, the metrics agent, ESO, Vault access.
set -euo pipefail
cd "$(dirname "$0")/../.."

CLUSTER=donations
K="kubectl --context kind-$CLUSTER"
METRICS_SERVER=https://github.com/kubernetes-sigs/metrics-server/releases/download/v0.8.0/components.yaml

if ! kind get clusters | grep -qx "$CLUSTER"; then
  kind create cluster --config sandbox/cluster/kind.yaml
fi

echo "--- metrics-server (for the HPA)"
$K apply -f "$METRICS_SERVER" >/dev/null
if ! $K -n kube-system get deployment metrics-server -o jsonpath='{.spec.template.spec.containers[0].args}' | grep -q kubelet-insecure-tls; then
  $K -n kube-system patch deployment metrics-server --type=json \
    -p '[{"op":"add","path":"/spec/template/spec/containers/0/args/-","value":"--kubelet-insecure-tls"}]'
fi

echo "--- Prometheus agent: pods' metrics to the central Prometheus"
$K apply -f sandbox/cluster/prometheus-agent.yaml >/dev/null

echo "--- External Secrets Operator"
helm upgrade --install external-secrets external-secrets --repo https://charts.external-secrets.io --version 3.0.0 \
  --kube-context "kind-$CLUSTER" -n external-secrets --create-namespace --wait --timeout 5m >/dev/null

echo "--- Vault access: token reviewer account, SecretStore for the donations namespace"
$K apply -f sandbox/cluster/vault-auth.yaml >/dev/null
$K create namespace donations --dry-run=client -o yaml | $K apply -f - >/dev/null
$K apply -f sandbox/cluster/secret-store.yaml >/dev/null
until $K -n vault get secret vault-auth-token -o jsonpath='{.data.token}' | grep -q .; do sleep 1; done
