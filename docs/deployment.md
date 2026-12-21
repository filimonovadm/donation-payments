# Deploying donation-payments

How the system runs: the two local setups, the Helm chart, secrets from Vault, and what changes when it moves into a company's
own infrastructure. The payment logic and its results are in the [README](../README.md).

- [Two setups](#two-setups)
- [Kubernetes locally](#kubernetes-locally)
- [In a company](#in-a-company)

## Two setups

The same code and the same images run in two independent setups, each with its own database and queue; nothing is
shared between them. Every result in the README says which one it comes from.

| | Docker Compose | Kubernetes (kind) |
|---|---|---|
| Proves | the payment logic under failure: no double charge, nothing lost, peaks absorbed | operations: zones, rolling deploys, disruption budgets, secrets from Vault |
| Results | chaos check, load test, dashboards, alert drill | zone drain, Vault access and outage checks |
| Runs on | a laptop in seconds, GitHub Codespaces, the Chaos workflow | a laptop, the Zone drain workflow |

What goes into a company is neither: it is the Helm chart, with the company's own database, queue and secret store
(see [In a company](#in-a-company)).

Nothing starts on its own: each setup is started by a command, by you, by a codespace or by a CI workflow
(on separate machines there).

```mermaid
flowchart TB
    subgraph k8s ["2 · Kubernetes"]
        direction LR
        subgraph kind ["kind cluster · 3 zones"]
            direction LR
            k_api["api × 3"] --> k_pg[("Postgres")]
            k_api --> k_nats[["NATS"]] --> k_worker["worker × 3"] --> k_psp["mock provider"]
            k_eso["External Secrets<br/>Operator"]
        end
        vault[("Vault container<br/>outside the cluster")]
        vault --> k_eso
    end

    subgraph compose ["1 · Docker Compose"]
        direction LR
        c_api["api"] --> c_pg[("Postgres")]
        c_api --> c_nats[["NATS"]] --> c_worker["worker"] --> c_psp["mock provider"]
        c_mon["Prometheus · Grafana"]
    end

    classDef c fill:#fff4e6,stroke:#e8590c,color:#7c2d12
    classDef k fill:#e7f5ff,stroke:#1971c2,color:#0b3d6b
    class c_api,c_pg,c_nats,c_worker,c_psp,c_mon c
    class k_api,k_pg,k_nats,k_worker,k_psp,k_eso,vault k
```

| Setup | Started with | Started by |
|---|---|---|
| 1 · Docker Compose | `docker compose up` | you, a GitHub codespace (on opening), the Chaos workflow |
| 2 · Kubernetes | `scripts/k8s-up.sh` | you, the Zone drain workflow |

The CI workflow starts neither: it runs the tests against its own Postgres and NATS containers.

## Kubernetes locally

Needs [kind](https://kind.sigs.k8s.io), kubectl and Helm):

```bash
scripts/k8s-up.sh                   # cluster with zone-a/b/c, image, metrics-server, the Helm release
scripts/zone-drain.sh               # drain zone-a under the 20x peak and check (~5 min)
kind delete cluster --name donations && docker rm -f donations-vault
```

`k8s-up.sh` also starts Vault next to the cluster (container `donations-vault`, UI on http://localhost:8200), installs
External Secrets Operator into it and keeps the generated passwords and Vault's token in the git-ignored `.kind-secrets`. To install into another cluster, see [In a company](#in-a-company):

```bash
helm install donations deploy/helm/donation-payments -n donations -f values-production.yaml
```

## In a company

The system is split along the line most companies already draw between a platform team and a product team.
The **platform** gives a cluster spread over zones, a secret store, monitoring and managed data services; the **application**
arrives as one Helm chart that asks for them by name and never carries a password. In a company it looks like this:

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
            prom["Prometheus"]
        end
        pg[("Managed Postgres<br/>replicas in 3 zones")]
        nats[["NATS JetStream<br/>3 nodes · R3"]]
        vault[("Vault · Secrets Manager<br/>Yandex Lockbox")]
        graf["Grafana · long-term metrics<br/>central, all clusters"]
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
    prom -->|scrapes /metrics| api
    prom -->|scrapes /metrics| worker
    mon -.-> prom
    prom --> graf
    cd -->|helm upgrade| ns

    classDef app fill:#d3f9d8,stroke:#2b8a3e,color:#1b4332
    classDef plat fill:#e7f5ff,stroke:#1971c2,color:#0b3d6b
    classDef ext fill:#f1f3f5,stroke:#868e96,color:#343a40
    class api,worker,secret,mon app
    class ingress,eso,prom,pg,nats,vault,graf,cd plat
    class donor,psp ext
```

Green is what this repository ships: one Helm chart, plus alert rules and dashboards as files. Blue is what the company's
platform already runs. In the local kind setup the blue boxes are stand-ins: Postgres, NATS and the mock provider run inside
the cluster as single pods, Vault is a container next to it, and Prometheus and Grafana run only in Docker Compose
(see [the two local setups](#two-setups)).

**Secrets, end to end.** No password is in the repository, in the chart or in a values file. The chain is the one
a company would run, and it runs in the local cluster too ([`scripts/k8s-up.sh`](../scripts/k8s-up.sh)):

```mermaid
sequenceDiagram
    autonumber
    participant Sec as Security team<br/>(locally: k8s-up.sh)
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

Locally Vault runs **outside the cluster**, as a company's Vault does: a container next to the kind nodes, in dev mode (in memory).
To check tokens from outside, Vault gets the API address, the cluster's CA certificate and a token of a service account that may
only call TokenReview ([`deploy/kind/vault-auth.yaml`](../deploy/kind/vault-auth.yaml)); inside the cluster it is reached as
`vault.vault.svc`, a Service pointing at the outside address. The passwords and Vault's root token are generated once
into a git-ignored file and written to Vault on every run. Vault is under the BSL licence; [OpenBao](https://openbao.org), its open-source fork, works the same here.

**Plugging it into a company.** Copy [`values-production.example.yaml`](../deploy/helm/donation-payments/values-production.example.yaml),
fill in a handful of values; nothing in the templates or the code changes:

| Piece | Here | In a company | What to change |
|---|---|---|---|
| Kubernetes | kind, three nodes labelled as zones | EKS, GKE, Yandex Managed Kubernetes: nodes carry `topology.kubernetes.io/zone` already | nothing |
| Secrets | Vault in dev mode, a container outside the cluster | the company's Vault, AWS Secrets Manager, Yandex Lockbox | a `ClusterSecretStore` from the platform team; `externalSecret.secretStoreRef`, `remotePath` |
| Database | Postgres StatefulSet in one zone | managed Postgres with replicas across zones | `postgres.enabled=false`, `database.host`, `sslmode=require` |
| Queue | one NATS pod | 3-node JetStream cluster, R3 streams | `nats.enabled=false`, `natsUrl` |
| Payment provider | mock with injected faults | the provider's test mode, then live | `providerUrl`, and a client for its API ([one interface](../internal/payment/processor.go)) |
| Images | built locally, loaded into kind | the company registry, pushed by CI | `image.repository`, `image.tag` |
| Deploys | `scripts/k8s-up.sh` | GitOps (Argo CD, Flux) or `helm upgrade` from CI | a values file per environment |
| Monitoring | Prometheus and Grafana in Docker Compose | the company's Prometheus stack | pods carry scrape annotations; load [`alerts.yml`](../deploy/prometheus/alerts.yml) and the [dashboards](../deploy/grafana/dashboards) |
