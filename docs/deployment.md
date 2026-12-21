# Deploying donation-payments

What runs where, how secrets and metrics reach the application, and what changes when it moves into a company's own
infrastructure. The payment logic and its results are in the [README](../README.md).

- [What runs where](#what-runs-where)
- [In a company](#in-a-company)
- [Secrets](#secrets)
- [Metrics](#metrics)
- [Plugging it into a company](#plugging-it-into-a-company)

## What runs where

One setup, shaped like a company's: **only the application runs in Kubernetes**. Everything it depends on runs outside
the cluster, the way a company runs managed or shared services. Locally the cluster is kind (three nodes labelled as zones)
and the outside services are containers from [`sandbox/infra/compose.yaml`](../sandbox/infra/compose.yaml) on the cluster's Docker network,
so pods reach them by name.

```mermaid
flowchart TB
    subgraph kind ["kind cluster · 3 zones"]
        direction LR
        api["api × 3"]
        worker["worker × 3"]
        eso["External Secrets<br/>Operator"]
        agent["Prometheus agent"]
    end
    subgraph outside ["outside the cluster"]
        direction LR
        pg[("Postgres")]
        nats[["NATS JetStream"]]
        psp["mock payment<br/>provider"]
        vault[("Vault")]
        prom["Prometheus · alerts<br/>Grafana"]
    end
    api --> pg
    api --> nats
    worker --> psp
    eso --> vault
    agent --> prom

    classDef app fill:#d3f9d8,stroke:#2b8a3e,color:#1b4332
    classDef plat fill:#e7f5ff,stroke:#1971c2,color:#0b3d6b
    class api,worker app
    class eso,agent,pg,nats,psp,vault,prom plat
```

Arrows show who calls whom: the API writes to Postgres and publishes to NATS; the worker also reads NATS, writes Postgres and calls
the provider, which sends webhooks back to the API through its NodePort; External Secrets Operator reads Vault; the agent sends
metrics to the central Prometheus.

Nothing starts on its own:

| Who starts it | Where |
|---|---|
| you | your machine: `sandbox/up.sh` (needs Docker, kind, kubectl, Helm) |
| GitHub Codespaces | the codespace, on opening |
| the Chaos and Zone drain workflows | a fresh GitHub runner each time |

The CI workflow starts none of it: it runs the tests against its own Postgres and NATS containers.

The repository follows the same line. At the root is the product: the Go code and the Helm chart that installs it.
Everything that stands in for a company on one machine is in [`sandbox/`](../sandbox), one folder per layer, each with its own `up.sh`:

| Path | Layer |
|---|---|
| `cmd/`, `internal/`, `migrations/`, `Dockerfile` | the application |
| [`deploy/helm/donation-payments`](../deploy/helm/donation-payments) | how it is installed into any cluster |
| [`sandbox/cluster`](../sandbox/cluster) | the kind cluster and the platform pieces in it: External Secrets Operator, Vault login, SecretStore, Prometheus agent |
| [`sandbox/infra`](../sandbox/infra) | the services outside the cluster; `monitoring/` holds the Prometheus config, the alert rules with their tests and the Grafana dashboards |
| [`sandbox/app`](../sandbox/app) | builds the image and installs the chart into the kind cluster |
| [`sandbox/checks`](../sandbox/checks) | chaos check, k6 load test, zone drain |

```bash
sandbox/up.sh                         # cluster, then the outside services, then the app (about 3 minutes)
sandbox/app/up.sh                     # after a code change: new image, helm upgrade
sandbox/checks/zone-drain.sh          # drain zone-a under the 20x peak (~5 min)
kind delete cluster --name donations && docker compose -f sandbox/infra/compose.yaml down   # stop it all
```

The cluster comes first only because the outside containers join its Docker network. Passwords and Vault's root token are
generated once into the git-ignored `sandbox/infra/.env`; Vault's UI is on http://localhost:8200.

## In a company

The system is split along the line most companies already draw between a platform team and a product team.
The **platform** gives a cluster spread over zones, a secret store, monitoring and managed data services; the **application**
arrives as one Helm chart that asks for them by address and never carries a password.

```mermaid
flowchart LR
    donor(["Donors<br/>widget on NPO sites"])
    psp["Payment provider<br/>external"]

    subgraph company ["Company infrastructure"]
        subgraph cluster ["Kubernetes cluster · 3 zones"]
            ingress["Ingress /<br/>load balancer"]
            subgraph ns ["namespace donations · Helm chart from this repo"]
                api["api × 3<br/>one per zone · PDB · HPA"]
                worker["worker × 3<br/>one per zone · PDB"]
                secret["ExternalSecret<br/>→ Secret"]
                mon["alert rules · dashboards<br/>(files in this repo)"]
            end
            eso["External Secrets<br/>Operator"]
            agent["metrics agent"]
        end
        pg[("Managed Postgres<br/>replicas in 3 zones")]
        nats[["NATS JetStream<br/>3 nodes · R3"]]
        vault[("Vault · Secrets Manager<br/>Yandex Lockbox")]
        prom["Prometheus · alerts<br/>central, all clusters"]
        graf["Grafana"]
        cd["CI · registry ·<br/>GitOps (Argo CD)"]
    end

    donor --> ingress --> api
    api --> pg
    api --> nats --> worker
    worker --> pg
    worker --> psp
    psp -->|signed webhooks| ingress
    vault --> eso --> secret
    secret --> api
    secret --> worker
    agent -->|scrapes /metrics| api
    agent -->|scrapes /metrics| worker
    agent -->|remote write| prom
    mon -.-> prom
    prom --> graf
    cd -->|helm upgrade| ns

    classDef app fill:#d3f9d8,stroke:#2b8a3e,color:#1b4332
    classDef plat fill:#e7f5ff,stroke:#1971c2,color:#0b3d6b
    classDef ext fill:#f1f3f5,stroke:#868e96,color:#343a40
    class api,worker,secret,mon app
    class ingress,eso,agent,prom,pg,nats,vault,graf,cd plat
    class donor,psp ext
```

Green is what this repository ships: one Helm chart, plus alert rules and dashboards as files. Blue is what the
company's platform already runs; locally each blue box has a stand-in in `sandbox/`, one to one.

## Secrets

No password is in the repository, in the chart or in a values file. The chain is the one a company would run, and it runs
locally too:

```mermaid
sequenceDiagram
    autonumber
    participant Sec as Security team<br/>(locally: infra/up.sh)
    participant V as Vault
    participant E as External Secrets<br/>Operator
    participant K as Kubernetes API
    participant P as api / worker pods
    Sec->>V: write secret/donations (db-password, webhook-secret)
    E->>K: short-lived token for service account vault-reader, audience "vault"
    E->>V: log in with that token (Kubernetes auth, role "donations")
    V->>K: TokenReview: is this token real, whose is it?
    V-->>E: read-only access to secret/donations, nothing else
    E->>K: create / update Secret donation-secrets (every minute)
    P->>K: read the Secret at start
```

What was checked on the running cluster:

| Situation | What happens |
|---|---|
| Another service account in the same namespace logs in to Vault | refused (403) |
| `vault-reader` asks for a path other than `secret/donations` | refused (403) |
| A token issued for another audience is replayed against Vault | refused (403) |
| A value is changed in Vault | the Secret in the cluster follows within 40 s; pods pick it up on restart (webhooks signed with the new value accepted) |
| Vault is down | the Secret keeps its last value; pods restart and payments go through |
| Vault comes back empty | the Secret is not wiped; the error is visible on the `ExternalSecret` |

Vault runs outside the cluster, as a company's Vault does, so it does not trust the cluster by default. To check tokens it gets
the API address, the cluster's CA certificate and a token of a service account that may only call TokenReview
([`sandbox/cluster/vault-auth.yaml`](../sandbox/cluster/vault-auth.yaml)). The SecretStore reaches it by name
([`sandbox/cluster/secret-store.yaml`](../sandbox/cluster/secret-store.yaml)); in a company that is `https://vault.company.internal`.
Locally Vault is in dev mode (in memory), so `sandbox/infra/up.sh` writes the secret into it on every run. Vault is under the BSL
licence; [OpenBao](https://openbao.org), its open-source fork, works the same here.

What was checked with Vault outside the cluster:

| Situation | What happens |
|---|---|
| Another service account in the same namespace logs in to Vault | refused (403) |
| `vault-reader` asks for a path other than `secret/donations` | refused (403) |
| A token issued for another audience is replayed against Vault | refused (403) |
| A value is changed in Vault | the Secret in the cluster follows within 40 s; pods pick it up on restart (webhooks signed with the new value accepted) |
| Vault is down | the Secret keeps its last value; pods restart and payments go through |
| Vault comes back empty | the Secret is not wiped; the error is visible on the `ExternalSecret` |

## Metrics

The central Prometheus does not reach into clusters. A Prometheus in agent mode inside the cluster
([`sandbox/cluster/prometheus-agent.yaml`](../sandbox/cluster/prometheus-agent.yaml)) finds the pods by their `prometheus.io/*`
annotations, scrapes them and sends the samples out by remote write, labelled with the cluster, pod and node. The alert rules
and Grafana work on the central side, the same for every cluster. Checked: with the workers scaled to zero,
`NoPaymentWorkers` fired at the central Prometheus after its two minutes and cleared when they came back.

In a company the agent is the platform's collector (Prometheus agent, Grafana Alloy, an OpenTelemetry Collector, or
kube-prometheus-stack with a ServiceMonitor); the application only carries the annotations, the
[alert rules](../sandbox/infra/monitoring/alerts.yml) and the [dashboards](../sandbox/infra/monitoring/grafana/dashboards).
They live with the monitoring setup here; in a company the product team usually keeps them and the platform loads them.

## Plugging it into a company

The chart has one [`values.yaml`](../deploy/helm/donation-payments/values.yaml): it runs the sandbox, and each value a company
changes carries a `company:` note. Override those in a values file of your own; nothing in the templates or the code changes:

```bash
helm install donations deploy/helm/donation-payments -n donations -f my-values.yaml
```

| Piece | Here | In a company | What to change |
|---|---|---|---|
| Kubernetes | kind, three nodes labelled as zones | EKS, GKE, Yandex Managed Kubernetes: nodes carry `topology.kubernetes.io/zone` already | nothing |
| Database | one Postgres container | managed Postgres with replicas across zones | `database.host`, `sslmode=require` |
| Queue | one NATS container | 3-node JetStream cluster, R3 streams | `natsUrl` |
| Secrets | Vault in dev mode, a container | the company's Vault, AWS Secrets Manager, Yandex Lockbox | a `ClusterSecretStore` from the platform team; `externalSecret.secretStoreRef`, `remotePath` |
| Payment provider | mock with injected faults | the provider's test mode, then live | `providerUrl`, and a client for its API ([one interface](../internal/payment/processor.go)) |
| Traffic in | a NodePort on localhost:8080 | the company's ingress or load balancer | `api.service.type` (ClusterIP by default) and an Ingress |
| Metrics | Prometheus agent in the cluster, Prometheus and Grafana outside | the company's collector and central Prometheus / Grafana | load the alert rules and dashboards from `sandbox/infra/monitoring` |
| Images | built locally, loaded into kind | the company registry, pushed by CI | `image.repository`, `image.tag` |
| Deploys | `sandbox/app/up.sh` | GitOps (Argo CD, Flux) or `helm upgrade` from CI | a values file per environment |
