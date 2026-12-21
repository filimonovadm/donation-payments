#!/usr/bin/env bash
# Layer 2: the services outside the cluster (sandbox/infra/compose.yaml): Postgres,
# NATS, the mock provider, Vault, the central Prometheus and Grafana.
# Needs the cluster: the containers join its Docker network, and Vault is
# told how to check the cluster's tokens. Safe to run again.
set -euo pipefail
cd "$(dirname "$0")/../.."

CLUSTER=donations
K="kubectl --context kind-$CLUSTER"
ENV=sandbox/infra/.env

# Passwords never touch git. Made once into the git-ignored sandbox/infra/.env,
# which docker compose reads. Once: Postgres keeps its first password.
touch "$ENV" && chmod 600 "$ENV"
for key in VAULT_ROOT_TOKEN DB_PASSWORD WEBHOOK_SECRET; do
  if ! grep -q "^$key=." "$ENV"; then
    bytes=16; [ "$key" = WEBHOOK_SECRET ] && bytes=32
    echo "$key=$(openssl rand -hex $bytes)" >> "$ENV"
  fi
done
set -a
# shellcheck disable=SC1090
source "$ENV"
set +a

echo "--- Postgres, NATS, provider, Vault, Prometheus, Grafana"
docker compose -f sandbox/infra/compose.yaml up -d --build --wait postgres nats provider vault prometheus grafana

# Vault in dev mode keeps everything in memory: write it all on every run.
vault() { docker exec -i -e VAULT_ADDR=http://127.0.0.1:8200 -e VAULT_TOKEN="$VAULT_ROOT_TOKEN" donations-vault vault "$@"; }
echo "--- Vault: the secret, a read-only policy, login for the cluster's donations namespace"
vault kv put secret/donations db-password="$DB_PASSWORD" webhook-secret="$WEBHOOK_SECRET" >/dev/null
vault policy write donations-read - >/dev/null <<'POLICY'
path "secret/data/donations" { capabilities = ["read"] }
POLICY
vault auth list | grep -q '^kubernetes/' || vault auth enable kubernetes >/dev/null
# To check a token Vault needs where the API is, its CA certificate, and a
# token allowed to call TokenReview (sandbox/cluster/vault-auth.yaml).
$K -n vault get configmap kube-root-ca.crt -o jsonpath='{.data.ca\.crt}' |
  vault write auth/kubernetes/config kubernetes_host="https://$CLUSTER-control-plane:6443" \
  kubernetes_ca_cert=- disable_local_ca_jwt=true \
  token_reviewer_jwt="$($K -n vault get secret vault-auth-token -o jsonpath='{.data.token}' | base64 -d)" >/dev/null
vault write auth/kubernetes/role/donations \
  bound_service_account_names=vault-reader bound_service_account_namespaces=donations \
  audience=vault policies=donations-read ttl=15m >/dev/null
