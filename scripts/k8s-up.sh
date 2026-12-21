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

# --- secrets: Vault + External Secrets Operator ------------------------
# Passwords never touch git. They are made once into the git-ignored file
# .kind-secrets (the Postgres volume keeps the first password, so it must
# not change between runs) and written to Vault on every run, because
# Vault in dev mode keeps them in memory only.
if [ ! -f .kind-secrets ]; then
  {
    echo "VAULT_ROOT_TOKEN=$(openssl rand -hex 16)"
    echo "DB_PASSWORD=$(openssl rand -hex 16)"
    echo "WEBHOOK_SECRET=$(openssl rand -hex 32)"
  } > .kind-secrets
  chmod 600 .kind-secrets
fi
# shellcheck disable=SC1091
source .kind-secrets

echo "--- Vault (dev mode) and External Secrets Operator"
helm upgrade --install vault vault --repo https://helm.releases.hashicorp.com --version 0.35.0 \
  --kube-context "kind-$CLUSTER" -n vault --create-namespace -f deploy/kind/vault-values.yaml \
  --set server.dev.devRootToken="$VAULT_ROOT_TOKEN" --wait --timeout 5m >/dev/null
helm upgrade --install external-secrets external-secrets --repo https://charts.external-secrets.io --version 3.0.0 \
  --kube-context "kind-$CLUSTER" -n external-secrets --create-namespace --wait --timeout 5m >/dev/null

vault() { $K -n vault exec -i vault-0 -- env VAULT_TOKEN="$VAULT_ROOT_TOKEN" vault "$@"; }
echo "--- Vault: secret, read-only policy, Kubernetes login for the donations namespace"
vault kv put secret/donations db-password="$DB_PASSWORD" webhook-secret="$WEBHOOK_SECRET" >/dev/null
vault policy write donations-read - >/dev/null <<'POLICY'
path "secret/data/donations" { capabilities = ["read"] }
POLICY
vault auth list | grep -q '^kubernetes/' || vault auth enable kubernetes >/dev/null
vault write auth/kubernetes/config kubernetes_host=https://kubernetes.default.svc >/dev/null
vault write auth/kubernetes/role/donations \
  bound_service_account_names=vault-reader bound_service_account_namespaces=donations \
  audience=vault policies=donations-read ttl=15m >/dev/null

echo "--- app (Helm chart deploy/helm/donation-payments)"
$K create namespace donations --dry-run=client -o yaml | $K apply -f - >/dev/null
$K apply -f deploy/kind/secret-store.yaml >/dev/null
# Postgres applies these on its first start (empty volume), as in compose.
# Helm cannot read files outside the chart, so the ConfigMap is made here.
$K -n donations create configmap migrations --from-file=migrations/ --dry-run=client -o yaml | $K apply -f - >/dev/null
helm upgrade --install donations deploy/helm/donation-payments --kube-context "kind-$CLUSTER" \
  -n donations -f deploy/helm/donation-payments/values-kind.yaml --wait --timeout 5m >/dev/null
$K -n donations wait externalsecret/donation-secrets --for=condition=Ready --timeout=60s
# The image tag stays "dev", and the Secret may have changed in Vault:
# restart so pods pick up both.
$K -n donations rollout restart deployment/api deployment/worker statefulset/provider >/dev/null

for w in statefulset/postgres statefulset/nats statefulset/provider deployment/api deployment/worker; do
  $K -n donations rollout status "$w" --timeout=180s
done

echo
$K -n donations get pods -o wide --sort-by=.spec.nodeName
echo
echo "API:  $K -n donations port-forward svc/api 8180:8080   then http://localhost:8180"
