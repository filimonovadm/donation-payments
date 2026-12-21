#!/usr/bin/env bash
# Brings the system up in a local kind cluster with three emulated zones.
# Safe to run again: it only creates what is missing and applies changes.
#
#   scripts/k8s-up.sh
#   kind delete cluster --name donations && docker rm -f donations-vault   # to remove it all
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

# Vault runs outside the cluster, as a company's Vault does: a container on
# kind's Docker network, dev mode (in memory, unsealed). Only the UI port is
# published, on localhost. kind delete cluster does not remove it:
#   docker rm -f donations-vault
echo "--- Vault (dev mode, outside the cluster)"
if [ -z "$(docker ps -q -f name=^donations-vault$)" ]; then
  docker rm -f donations-vault >/dev/null 2>&1 || true
  docker run -d --name donations-vault --network kind --cap-add=IPC_LOCK -p 127.0.0.1:8200:8200 \
    -e VAULT_DEV_ROOT_TOKEN_ID="$VAULT_ROOT_TOKEN" -e VAULT_DEV_LISTEN_ADDRESS=0.0.0.0:8200 \
    hashicorp/vault:2.2.2 >/dev/null
fi
vault() { docker exec -i -e VAULT_ADDR=http://127.0.0.1:8200 -e VAULT_TOKEN="$VAULT_ROOT_TOKEN" donations-vault vault "$@"; }
until vault status >/dev/null 2>&1; do sleep 1; done

echo "--- cluster side: a name for Vault, a token reviewer account"
$K apply -f deploy/kind/vault-auth.yaml >/dev/null
vault_ip=$(docker inspect -f '{{(index .NetworkSettings.Networks "kind").IPAddress}}' donations-vault)
$K apply -f - >/dev/null <<SLICE
apiVersion: discovery.k8s.io/v1
kind: EndpointSlice
metadata:
  name: vault-outside
  namespace: vault
  labels: {kubernetes.io/service-name: vault}
addressType: IPv4
ports: [{name: http, port: 8200}]
endpoints: [{addresses: ["$vault_ip"]}]
SLICE
until $K -n vault get secret vault-auth-token -o jsonpath='{.data.token}' | grep -q .; do sleep 1; done

echo "--- External Secrets Operator"
helm upgrade --install external-secrets external-secrets --repo https://charts.external-secrets.io --version 3.0.0 \
  --kube-context "kind-$CLUSTER" -n external-secrets --create-namespace --wait --timeout 5m >/dev/null

echo "--- Vault: secret, read-only policy, Kubernetes login for the donations namespace"
vault kv put secret/donations db-password="$DB_PASSWORD" webhook-secret="$WEBHOOK_SECRET" >/dev/null
vault policy write donations-read - >/dev/null <<'POLICY'
path "secret/data/donations" { capabilities = ["read"] }
POLICY
vault auth list | grep -q '^kubernetes/' || vault auth enable kubernetes >/dev/null
# Outside the cluster Vault needs three things to check a token: where the
# API is, its CA certificate, and a token allowed to call TokenReview.
$K -n vault get configmap kube-root-ca.crt -o jsonpath='{.data.ca\.crt}' |
  vault write auth/kubernetes/config kubernetes_host="https://$CLUSTER-control-plane:6443" \
  kubernetes_ca_cert=- disable_local_ca_jwt=true \
  token_reviewer_jwt="$($K -n vault get secret vault-auth-token -o jsonpath='{.data.token}' | base64 -d)" >/dev/null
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
