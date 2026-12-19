# GitOps Microservices, Canary Rollouts & Chaos Resilience Platform

A production-style, **$0-budget** Kubernetes platform built to run lean on a single 16 GB RAM Linux workstation. It combines a 3-node local Kubernetes cluster (`k3d`), a hardened Express.js (Node.js) microservices stack, GitOps delivery (`FluxCD` + `SOPS`/`age`), CI security gates (`Gitleaks`, `Hadolint`, `Trivy`), SLO-driven observability (`Prometheus`, `Alertmanager -> Discord`, `Grafana`, `Loki`), automated canary rollouts (`Flagger` + `k6`), MinIO S3 backups, and live chaos engineering drills with blameless postmortems.

> **Build tracker:** [`PROGRESS.md`](./PROGRESS.md) (Milestones 1–6: **All Completed**) | **Chaos & DR Postmortems:** [`docs/postmortems/POSTMORTEM.md`](./docs/postmortems/POSTMORTEM.md)

---

## Table of Contents

- [Architecture & System Design](#architecture--system-design)
  - [1. Cluster & Runtime Architecture](#1-cluster--runtime-architecture)
  - [2. Application Request & Job Processing Flow](#2-application-request--job-processing-flow)
  - [3. GitOps, CI Security & Canary Rollout Pipeline](#3-gitops-ci-security--canary-rollout-pipeline)
- [Tech Stack & Hardware Constraints](#tech-stack--hardware-constraints)
- [Implemented Platform (Milestones 1–6)](#implemented-platform-milestones-16)
- [Verified Resilience & DR Results](#verified-resilience--dr-results)
- [Repository Structure](#repository-structure)
- [Quickstart & Operational Drills](#quickstart--operational-drills)

---

## Architecture & System Design

### 1. Cluster & Runtime Architecture

The platform runs on a **3-node `k3d` (k3s-in-Docker) cluster** (`1` control-plane server + `2` worker agents) with default Traefik disabled in favor of `ingress-nginx` and loopback-only host port bindings (`127.0.0.1:8880` / `8443`).

```mermaid
flowchart TB
    Client["Client / k6 Load Generator"] -->|"HTTP 127.0.0.1:8880"| K3dLB["k3d LoadBalancer Container"]

    subgraph K3d["k3d Cluster (1 Server + 2 Agents, rancher/k3s:v1.35.2-k3s1)"]
        K3dLB -->|"Port 80 / 443"| Ingress["ingress-nginx Controller\n(LoadBalancer Service + Metrics)"]

        subgraph AppNS["Namespace: app (ResourceQuota + LimitRange)"]
            Ingress -->|"Primary / Canary Weight"| APISvc["Flagger-Managed Services\n(api-primary / api-canary)"]
            APISvc --> API["api-primary (2 replicas, Node 22 :8080)"]
            APISvc -.-> APICanary["api canary (Flagger-managed)"]

            Worker["worker (1 replica, Node 22 :9090)"]

            API -->|"Cache & Enqueue"| RedisSvc["redis:7-alpine\n(maxmemory 64mb, allkeys-lru)"]
            Worker -->|"BRPOP jobs:queue"| RedisSvc

            API -->|"Insert / Query jobs"| PGSvc["postgres:16-alpine StatefulSet\n(1Gi local-path PVC)"]
            Worker -->|"Update job status"| PGSvc
            BackupJob["CronJob: postgres-backup\n(pg_dump -> S3 every 6h)"] -->|"Dump"| PGSvc
        end

        subgraph PlatformNS["Platform Control Plane"]
            Flux["FluxCD + SOPS/age\n(GitOps + Image Automation)"]
            Obs["kube-prometheus-stack + Loki/Promtail\n(Prometheus, Grafana, Alertmanager -> Discord)"]
            Flagger["Flagger\n(NGINX Canary Controller)"]
            MinIO["MinIO S3 Storage\n(1Gi PVC, pg-backups bucket)"]
        end

        Flux -.->|"Reconciles & decrypts"| AppNS
        Obs -.->|"Scrapes /metrics & logs"| AppNS
        Flagger -.->|"Shifts canary weight"| Ingress
        Flagger -.->|"Queries SLO metrics"| Obs
        BackupJob -->|"Uploads .sql.gz"| MinIO
    end
```

---

### 2. Application Request & Job Processing Flow

```mermaid
sequenceDiagram
    autonumber
    participant C as Client / k6
    participant I as ingress-nginx
    participant A as Express.js API (2 replicas)
    participant R as Redis (Cache + Queue)
    participant P as PostgreSQL (StatefulSet)
    participant W as Node.js Worker (1 replica)

    Note over C,W: Write Path — Enqueue Job
    C->>I: POST /api/jobs {"payload": "..."}
    I->>A: Forward HTTP request
    A->>A: Check fault hooks (INJECT_LATENCY_MS / INJECT_ERROR_RATE)
    A->>P: INSERT INTO jobs (status='queued') RETURNING id
    A->>R: LPUSH jobs:queue <job_id>
    A->>R: DEL jobs:latest (invalidate cache)
    A-->>C: 201 Created (X-App-Version header)

    Note over R,W: Async Processing Path
    W->>R: BRPOP jobs:queue (2s timeout)
    R-->>W: job_id
    W->>P: UPDATE jobs SET status='done', processed_at=NOW()
    W->>R: DEL jobs:latest (invalidate cache)

    Note over C,P: Read Path — Cache Hit / Miss
    C->>I: GET /api/jobs
    I->>A: Forward HTTP request
    A->>R: GET jobs:latest
    alt Cache HIT
        R-->>A: Cached JSON
        A-->>C: 200 OK (X-Cache: HIT)
    else Cache MISS
        A->>P: SELECT ... FROM jobs ORDER BY id DESC LIMIT 20
        P-->>A: Rows
        A->>R: SET jobs:latest <json> EX 15s
        A-->>C: 200 OK (X-Cache: MISS)
    end
```

---

### 3. GitOps, CI Security & Canary Rollout Pipeline

```mermaid
flowchart LR
    Dev["PR / Push to main"] --> CI["GitHub Actions CI"]

    subgraph SecurityGates["CI Security Gates (M3)"]
        CI --> Gitleaks["Gitleaks\n(Full-History Secret Scan)"]
        CI --> Hadolint["Hadolint\n(Dockerfile Lint)"]
        CI --> Tests["npm test"]
        CI --> Trivy["Trivy\n(Fail on HIGH/CRITICAL CVEs)"]
    end

    SecurityGates -->|"Push SemVer Tag"| GHCR["ghcr.io Registry"]
    GHCR -->|"ImageRepository / ImagePolicy"| FluxAuto["Flux Image Automation"]
    FluxAuto -->|"Auto-commit tag bump"| GitRepo["GitHub Repo (Kustomize + SOPS)"]

    GitRepo -->|"Pull & Decrypt via age"| FluxCD["FluxCD Controllers"]
    FluxCD -->|"Apply Canary Spec"| Flagger["Flagger Canary Rollout (M5)"]

    Flagger -->|"Gradual Weight Shift + k6"| Metrics["Prometheus SLO Check\n(5xx < 1%, p99 < 500ms)"]
    Metrics -->|"SLOs Healthy"| Promote["Promote to 100%"]
    Metrics -->|"SLO Breached"| Rollback["Auto-Rollback to Primary + Discord Alert"]
```

---

## Tech Stack & Hardware Constraints

- **Budget:** **$0** (100% local Kubernetes + free GitHub Actions, `ghcr.io`, and Discord webhooks).
- **Host Footprint:** Tuned for a local Linux workstation (**16 GB RAM**, AMD Ryzen 5 4600H) with strict per-container `requests`/`limits`, namespace `ResourceQuota`/`LimitRange`, and 24h observability retention (<1.5 GB total monitoring footprint).
- **Core Stack:**
  - **Cluster & Ingress:** `k3d` (`rancher/k3s:v1.35.2-k3s1`), `ingress-nginx` (Prometheus metrics enabled)
  - **Application:** Node.js `22` (`express`, `pg`, `ioredis`, `prom-client`, structured JSON logs), multi-stage `node:22-alpine` non-root UID `1000`, `readOnlyRootFilesystem: true`, `enableServiceLinks: false`, 5s graceful `SIGTERM` drain
  - **Data Tier:** PostgreSQL `16-alpine` (`StatefulSet`, `1Gi` PVC, UID/GID `70`) & Redis `7-alpine` (`--maxmemory 64mb --maxmemory-policy allkeys-lru`)
  - **GitOps & Secrets:** FluxCD v2 (`source`, `kustomize`, `helm`, `notification`, `image-reflector`, `image-automation`), Kustomize (`base` + `overlays/local`), Mozilla SOPS + `age`
  - **CI & Supply Chain:** GitHub Actions, Gitleaks, Hadolint, Trivy (`HIGH,CRITICAL`), `ghcr.io`
  - **Observability & Alerting:** `kube-prometheus-stack` (Prometheus, Alertmanager -> Discord, Grafana), `loki-stack` (Loki + Promtail), `ServiceMonitor`, `PrometheusRule`, `AlertmanagerConfig`
  - **Progressive Delivery, DR & Chaos:** Flagger, Grafana `k6`, MinIO S3 storage, `pg_dump` `CronJob`, `tc netem` / pod-kill / eviction / DB saturation scripts

---

## Implemented Platform (Milestones 1–6)

| Milestone | Scope | Status |
| :--- | :--- | :--- |
| **M1: Lean Local Cluster & App Baseline** | 3-node `k3d` cluster (`127.0.0.1` ports), `ingress-nginx`, `ResourceQuota`/`LimitRange`, PostgreSQL `StatefulSet`, Redis, hardened Express.js API + Worker with probes & graceful shutdown. | Completed |
| **M2: GitOps & Zero-Cost Secrets** | Kustomize (`apps/base` + `apps/overlays/local`), SOPS + `age` encrypted secrets, FluxCD bootstrapped to `clusters/local` with in-cluster decryption. | Completed |
| **M3: CI Security Gates & Auto Image Updates** | GitHub Actions (`Gitleaks`, `Hadolint`, `npm test`, `Trivy` fail on `HIGH`/`CRITICAL` -> `ghcr.io`) + Flux `ImageRepository`, `ImagePolicy`, `ImageUpdateAutomation`. | Completed |
| **M4: SLO-Driven Observability & Alerting** | Lean `kube-prometheus-stack` + `loki-stack` (<1.5 GB RAM, 24h retention), `ServiceMonitor`s, Four Golden Signals Grafana dashboard, SLO `PrometheusRule`s, and SOPS-encrypted Alertmanager -> Discord routing. | Completed |
| **M5: Automated Canary Rollouts** | Flagger via Flux `HelmRelease`, `Canary` CRD for `api` (`request-success-rate >= 99%`, `request-duration <= 500ms`), `k6` load test (`load-tests/canary-load.js`), verified auto-rollback on 25% 500 injection. | Completed |
| **M6: Chaos Drills, Backups & Postmortems** | Local MinIO S3 store, automated 6h PostgreSQL backup `CronJob`, verified restore drill (`scripts/restore-drill.sh`), 4 chaos drills (`scripts/chaos-drills.sh`), and blameless [`POSTMORTEM.md`](./docs/postmortems/POSTMORTEM.md). | Completed |

---

## Verified Resilience & DR Results

Full timelines, root causes, and action items are documented in [`docs/postmortems/POSTMORTEM.md`](./docs/postmortems/POSTMORTEM.md):

- **Automated Canary Rollback (Flagger + k6):** Injected `INJECT_ERROR_RATE=0.25` into `v2`; Flagger advanced weight to `10%`, detected SLO breach on `request-success-rate`, halted advancement, and rolled back to `api-primary` automatically.
- **Disaster Recovery Restore Drill (`scripts/restore-drill.sh`):** Simulated catastrophic `DROP TABLE jobs` under live `k6` load; restored **`6,564` rows** from `s3://pg-backups/appdb-20261219T112507Z.sql.gz` in **`12s` measured RTO** (`0` snapshot data loss).
- **Chaos Drills Under Load (`scripts/chaos-drills.sh`):**
  - **Abrupt Pod Kill:** Replacement `api-primary` pod rescheduled and passed `/readyz` in ~7–12s while the second replica kept serving.
  - **Redis Memory Flood (75 MB into 64 MB cap):** Triggered real `allkeys-lru` evictions with zero Redis OOMKills and clean `X-Cache: MISS` fallback to PostgreSQL.
  - **PostgreSQL Connection Saturation:** Exposed superuser role sharing (`FATAL: sorry, too many clients already`); decoupled `/healthz` vs `/readyz` prevented cascading pod restart storms.
  - **Network Latency & Packet Loss:** Injected `400ms ± 50ms` delay + `15%` loss via `tc netem` with automatic `trap` cleanup; surfaced immediately on Grafana p95/p99 panels.

---

## Repository Structure

```text
.
├── .github/
│   ├── CODEOWNERS
│   └── workflows/ci.yml              # Gitleaks, Hadolint, npm test, Trivy, ghcr.io push
├── .sops.yaml                        # SOPS + age encryption rules (^(data|stringData)$)
├── apps/
│   ├── base/
│   │   ├── api/                      # Deployment, Ingress, Flagger Canary CRD
│   │   ├── worker/                   # Background worker Deployment & metrics Service
│   │   ├── postgres/                 # StatefulSet, Service, S3 backup CronJob
│   │   ├── redis/                    # Redis Deployment (64mb allkeys-lru) & Service
│   │   └── kustomization.yaml
│   ├── overlays/local/               # Local Kustomize overlay + SOPS-encrypted secrets
│   └── src/                          # Express.js API, Worker, tests, multi-stage Dockerfile
├── clusters/local/                   # FluxCD bootstrap, Kustomizations & Image Automation
├── docs/postmortems/
│   └── POSTMORTEM.md                 # Blameless postmortems for all 5 chaos & DR drills
├── infrastructure/
│   ├── cluster/k3d-config.yaml       # Declarative 3-node k3d cluster (127.0.0.1-bound)
│   ├── flagger/                      # Flagger HelmRepository & HelmRelease
│   ├── ingress-nginx/                # Lean ingress-nginx Helm values (metrics enabled)
│   ├── minio/                        # Local S3-compatible MinIO + SOPS root secret
│   ├── monitoring/                   # kube-prometheus-stack, Loki, ServiceMonitors, SLO rules,
│   │                                 # Golden Signals dashboard, Alertmanager -> Discord (SOPS)
│   └── namespaces/                   # app Namespace, ResourceQuota, LimitRange
├── load-tests/
│   └── canary-load.js                # Grafana k6 load & canary validation script
├── scripts/
│   ├── chaos-drills.sh               # Pod kill, tc netem, Redis eviction, DB saturation drills
│   └── restore-drill.sh              # End-to-end backup, DROP TABLE, MinIO restore & RTO check
└── PROGRESS.md                       # Complete milestone & task checklist
```

---

## Quickstart & Operational Drills

### Prerequisites
- Linux with Docker Engine, `k3d`, `kubectl`, `helm`, `flux`, `sops`, `age`, `k6`, `curl`

### 1. Provision Cluster & Ingress
```bash
k3d cluster create --config infrastructure/cluster/k3d-config.yaml
helm repo add ingress-nginx https://kubernetes.github.io/ingress-nginx && helm repo update
helm upgrade --install ingress-nginx ingress-nginx/ingress-nginx \
  --namespace ingress-nginx --create-namespace \
  -f infrastructure/ingress-nginx/values.yaml
```

### 2. Load SOPS `age` Key & Bootstrap FluxCD
```bash
kubectl create namespace flux-system
kubectl create secret generic sops-age \
  --namespace=flux-system \
  --from-file=age.agekey="$HOME/.config/sops/age/keys.txt"

flux bootstrap github \
  --owner=AnimeshA867 \
  --repository=GitOps-Microservices---Canary-Rollouts---Chaos-Resilience-Platform \
  --branch=main \
  --path=clusters/local \
  --personal \
  --components-extra=image-reflector-controller,image-automation-controller \
  --read-write-key
```

### 3. Run Load Tests, Canary Rollback, Chaos & Restore Drills
```bash
# Steady load against ingress (http://127.0.0.1:8880)
k6 run load-tests/canary-load.js

# Run all 4 chaos drills (pod-kill, net-chaos, redis-eviction, db-saturation)
./scripts/chaos-drills.sh all

# Run end-to-end MinIO backup + DROP TABLE + verified restore drill
./scripts/restore-drill.sh

# Stop cluster when finished to free host RAM
k3d cluster stop k3d-cluster
```
