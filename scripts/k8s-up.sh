#!/usr/bin/env bash
# Brings the whole system up locally:
#   - a kind cluster with three emulated zones, running donation-payments
#     only (api, worker), installed with the Helm chart;
#   - outside it, in docker-compose.yml, what a company runs as shared or
#     managed services: Postgres, NATS, the payment provider (a mock),
#     Vault, the central Prometheus and Grafana.
# Safe to run again: it only creates what is missing and applies changes.
#
#   scripts/k8s-up.sh
#   kind delete cluster --name donations && docker compose down   # to stop it all
set -euo pipefail
cd "$(dirname "$0")/.."

CLUSTER=donations
K="kubectl --context kind-$CLUSTER"
METRICS_SERVER=https://github.com/kubernetes-sigs/metrics-server/releases/download/v0.8.0/components.yaml

# The cluster comes first: it creates the Docker network "kind" that the
# compose services join, so pods reach them by container name.
if ! kind get clusters | grep -qx "$CLUSTER"; then
  kind create cluster --config deploy/kind/cluster.yaml
fi

# --- passwords --------------------------------------------------------
# Never in git. Made once into the git-ignored .env, which docker compose
# reads on its own. Once: Postgres keeps the first password of its volume.
touch .env && chmod 600 .env
for key in VAULT_ROOT_TOKEN DB_PASSWORD WEBHOOK_SECRET; do
  if ! grep -q "^$key=." .env; then
    bytes=16; [ "$key" = WEBHOOK_SECRET ] && bytes=32
    echo "$key=$(openssl rand -hex $bytes)" >> .env
  fi
done
set -a
# shellcheck disable=SC1091
source .env
set +a

echo "--- image"
docker build -q -t donation-payments:dev . >/dev/null
kind load docker-image donation-payments:dev --name "$CLUSTER"

echo "--- outside the cluster: Postgres, NATS, provider, Vault, Prometheus, Grafana"
docker compose up -d --wait postgres nats provider vault prometheus grafana

echo "--- metrics-server (for the HPA)"
$K apply -f "$METRICS_SERVER" >/dev/null
# kind's kubelets use self-signed certificates.
if ! $K -n kube-system get deployment metrics-server -o jsonpath='{.spec.template.spec.containers[0].args}' | grep -q kubelet-insecure-tls; then
  $K -n kube-system patch deployment metrics-server --type=json \
    -p '[{"op":"add","path":"/spec/template/spec/containers/0/args/-","value":"--kubelet-insecure-tls"}]'
fi

echo "--- metrics: the cluster's agent sends to the central Prometheus"
$K apply -f deploy/kind/prometheus-agent.yaml >/dev/null

# --- secrets: Vault + External Secrets Operator ------------------------
vault() { docker exec -i -e VAULT_ADDR=http://127.0.0.1:8200 -e VAULT_TOKEN="$VAULT_ROOT_TOKEN" donations-vault vault "$@"; }

echo "--- cluster side of Vault: a token reviewer account"
$K apply -f deploy/kind/vault-auth.yaml >/dev/null
until $K -n vault get secret vault-auth-token -o jsonpath='{.data.token}' | grep -q .; do sleep 1; done

echo "--- External Secrets Operator"
helm upgrade --install external-secrets external-secrets --repo https://charts.external-secrets.io --version 3.0.0 \
  --kube-context "kind-$CLUSTER" -n external-secrets --create-namespace --wait --timeout 5m >/dev/null

# Vault in dev mode keeps everything in memory: write it all on every run.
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
helm upgrade --install donations deploy/helm/donation-payments --kube-context "kind-$CLUSTER" \
  -n donations -f deploy/helm/donation-payments/values-kind.yaml --wait --timeout 5m >/dev/null
$K -n donations wait externalsecret/donation-secrets --for=condition=Ready --timeout=60s
# The image tag stays "dev", and the Secret may have changed in Vault:
# restart so pods pick up both.
$K -n donations rollout restart deployment/api deployment/worker >/dev/null
for w in deployment/api deployment/worker; do
  $K -n donations rollout status "$w" --timeout=180s
done

echo
$K -n donations get pods -o wide --sort-by=.spec.nodeName
cat <<EOF

API         http://localhost:8080
Grafana     http://localhost:3000
Prometheus  http://localhost:9090
Vault UI    http://localhost:8200   (token: VAULT_ROOT_TOKEN in .env)
EOF
