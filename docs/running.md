# Running it locally and testing

Needs Docker, [kind](https://kind.sigs.k8s.io), kubectl and Helm.

```bash
sandbox/up.sh      # the kind cluster with the app; Postgres, NATS, provider, Vault, Prometheus, Grafana next to it
curl -i -X POST localhost:8080/donations \
  -H 'Idempotency-Key: donation-1' -H 'Content-Type: application/json' \
  -d '{"amount_minor":2500,"currency":"USD","campaign_id":"giving-tuesday"}'
```

Send the same command twice: the second answer is `200` with the same `id`. Then `GET localhost:8080/donations/<id>` shows it `succeeded`.

| Service | Address |
|---|---|
| API | http://localhost:8080 |
| Grafana (business view on the home page, no login to view) | http://localhost:3000 |
| Prometheus | http://localhost:9090 |
| Vault (token: `VAULT_ROOT_TOKEN` in the generated `sandbox/infra/.env`) | http://localhost:8200 |
| Mock provider | http://localhost:8091 (`GET /charges` lists every charge) |

```bash
python3 sandbox/checks/chaos.py                                         # the chaos check (~8 min)
sandbox/checks/zone-drain.sh                                            # drain zone-a under the 20x peak (~5 min)
docker compose -f sandbox/infra/compose.yaml --profile load run --rm k6 # the load test (~3 min)
sandbox/app/up.sh                                                       # after a code change: new image, helm upgrade
kind delete cluster --name donations && docker compose -f sandbox/infra/compose.yaml down   # stop it all
```

To run the same check with one safeguard switched off: `sandbox/checks/without-safeguards/run.sh` (see
[Results](results.md#without-the-safeguards)). What runs where: [Deploying it](deployment.md).

## Tests

```bash
go test ./...                       # unit tests, no infrastructure needed
set -a; source sandbox/infra/.env; set +a   # the passwords sandbox/up.sh made
TEST_DATABASE_URL="postgres://donation:$DB_PASSWORD@localhost:5433/donation?sslmode=disable" \
TEST_NATS_URL=nats://localhost:4222 \
  go test ./... -race -count=1      # plus integration tests against real Postgres and NATS
```

The key tests were checked against deliberately broken code: remove the protection, the test fails.
CI runs on every push: gofmt, `go vet`, `govulncheck`, all tests with `-race` against real Postgres and NATS (a run with skipped
tests fails), alert rule tests, Helm lint, image build and `trivy` scan. The chaos check runs weekly and the zone drain on
every change to the Kubernetes setup; all results are public in the [Actions](https://github.com/filimonovadm/donation-payments/actions) tab.
