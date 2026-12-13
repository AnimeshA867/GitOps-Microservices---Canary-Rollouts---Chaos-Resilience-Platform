# GitOps Microservices, Canary Rollouts & Chaos Resilience Platform

A production-style, **$0-budget** Kubernetes platform built to run lean on a single 16 GB RAM Linux workstation. It combines a multi-node local Kubernetes cluster (`k3d`), a hardened Express.js (Node.js) microservices stack, GitOps delivery (`FluxCD` + `SOPS`/`age`), CI security gates, SLO-driven observability (`Prometheus`, `Alertmanager`, `Grafana`, `Loki`), automated canary rollouts (`Flagger` + `k6`), and chaos engineering drills with blameless postmortems.

> **Live build tracker:** See [`PROGRESS.md`](./PROGRESS.md) for current task-by-task status.

---

## Table of Contents

- [Architecture & System Design](#architecture--system-design)
  - [1. Cluster & Runtime Architecture](#1-cluster--runtime-architecture)
  - [2. Application Request & Job Processing Flow](#2-application-request--job-processing-flow)
  - [3. GitOps, CI Security & Canary Rollout Pipeline](#3-gitops-ci-security--canary-rollout-pipeline)
- [Tech Stack & Design Constraints](#tech-stack--design-constraints)
- [Implemented Components (Milestone 1)](#implemented-components-milestone-1)
  - [Cluster & Ingress Layer](#cluster--ingress-layer)
  - [Namespace Guardrails](#namespace-guardrails)
  - [Data Tier (PostgreSQL & Redis)](#data-tier-postgresql--redis)
  - [Application Tier (Express.js API & Worker)](#application-tier-expressjs-api--worker)
  - [API Endpoints, Metrics & Fault Hooks](#api-endpoints-metrics--fault-hooks)
- [Milestone Roadmap](#milestone-roadmap)
- [Repository Structure](#repository-structure)
- [Quickstart (Local Setup)](#quickstart-local-setup)

---

## Architecture & System Design

### 1. Cluster & Runtime Architecture

The platform runs on a **3-node `k3d` (k3s-in-Docker) cluster** (`1` control-plane server + `2` worker agents) with default Traefik disabled in favor of `ingress-nginx`.

```mermaid
flowchart TB
    Client["Client / k6 Load Generator"] -->|"HTTP :8880 / HTTPS :8443"| K3dLB["k3d LoadBalancer Container"]

    subgraph K3d["k3d Cluster (k3d-cluster: 1 Server + 2 Agents, rancher/k3s:v1.35.2-k3s1)"]
        K3dLB -->|"Port 80 / 443"| Ingress["ingress-nginx Controller\n(LoadBalancer Service + Metrics)"]

        subgraph AppNS["Namespace: app (ResourceQuota + LimitRange)"]
            Ingress -->|"Ingress / -> api:80"| APISvc["Service: api (ClusterIP :80)"]
            APISvc --> API1["Pod: api (Express.js / Node 22 :8080)"]
            APISvc --> API2["Pod: api (Express.js / Node 22 :8080)"]

            Worker["Pod: worker (Node 22 :9090)"]

            API1 & API2 -->|"Cache & Enqueue"| RedisSvc["Service: redis (ClusterIP :6379)"]
            Worker -->|"BRPOP jobs:queue"| RedisSvc
            RedisSvc --> RedisPod["Deployment: redis:7-alpine\n(maxmemory 64mb, allkeys-lru)"]

            API1 & API2 -->|"Insert / Query jobs"| PGSvc["Service: postgres (ClusterIP :5432)"]
            Worker -->|"Update job status"| PGSvc
            PGSvc --> PGPod["StatefulSet: postgres:16-alpine\n(PVC: 1Gi local-path)"]
        end

        subgraph PlatformNS["Platform Control Plane (M2 - M6)"]
            Flux["FluxCD + SOPS/age\n(GitOps Reconciliation)"]
            Obs["Prometheus + Alertmanager\nGrafana + Loki"]
            Flagger["Flagger\n(Canary Controller)"]
            Chaos["Chaos Drills + MinIO Backups"]
        end

        Flux -.->|"Reconciles manifests"| AppNS
        Obs -.->|"Scrapes /metrics & logs"| AppNS
        Flagger -.->|"Shifts traffic & checks SLOs"| Ingress
        Flagger -.->|"Queries error/latency SLOs"| Obs
    end
```

---

### 2. Application Request & Job Processing Flow

The Express.js API and Node.js background worker implement an asynchronous job queue with read-through caching, cache invalidation, and graceful shutdown draining.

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
    W->>W: Process job (~25ms simulated work)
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

Target delivery lifecycle across Milestones 2–5: every change flows through security scanning, GitOps reconciliation, and automated metric-gated canary promotion/rollback.

```mermaid
flowchart LR
    Dev["Developer Push / PR"] --> CI["GitHub Actions CI"]

    subgraph SecurityGates["CI Security Gates (M3)"]
        CI --> Hadolint["Hadolint\n(Dockerfile Lint)"]
        CI --> Gitleaks["Gitleaks\n(Secret Scan)"]
        CI --> Trivy["Trivy\n(Fail on HIGH/CRITICAL CVEs)"]
    end

    SecurityGates -->|"Build & Push Signed Tag"| GHCR["ghcr.io Container Registry"]
    GHCR -->|"ImageRepository / ImagePolicy"| FluxAuto["Flux Image Automation"]
    FluxAuto -->|"Auto-commit tag bump"| GitRepo["GitHub Repo (Kustomize + SOPS)"]

    GitRepo -->|"Pull & Decrypt via age key"| FluxCD["FluxCD Controller"]
    FluxCD -->|"Apply Canary Spec"| Flagger["Flagger Canary Rollout (M5)"]

    Flagger -->|"Gradual Traffic Shift + k6 Load"| Metrics["Prometheus SLO Check\n(5xx Rate & p95/p99 Latency)"]
    Metrics -->|"SLOs Healthy"| Promote["Promote v2 to 100%"]
    Metrics -->|"SLO Breached"| Rollback["Auto-Rollback to v1 + Alert"]
```

---

## Tech Stack & Design Constraints

- **Budget:** **$0** (no paid cloud clusters, no SaaS trials—100% local Kubernetes + free GitHub Actions & `ghcr.io`).
- **Host Footprint:** Tuned for a local Linux workstation (**16 GB RAM**, AMD Ryzen 5 4600H) with strict per-container `requests`/`limits` and namespace quotas to prevent host OOMKills.
- **Core Stack:**
  - **Cluster:** `k3d` (`rancher/k3s:v1.35.2-k3s1`, 1 server + 2 agents) on native Linux Docker Engine
  - **Ingress:** `ingress-nginx` (Helm-managed, Prometheus metrics enabled)
  - **Application:** Node.js `22` (`express`, `pg`, `ioredis`, `prom-client`, structured JSON logs), multi-stage build on `node:22-alpine` (non-root UID `1000`)
  - **Data Tier:** PostgreSQL `16-alpine` (`StatefulSet` + `local-path` PVC) & Redis `7-alpine` (`allkeys-lru`)
  - **GitOps & Secrets (M2):** FluxCD, Kustomize (`base` + `overlays/local`), Mozilla SOPS + `age`
  - **CI & Supply Chain (M3):** GitHub Actions, Hadolint, Trivy, Gitleaks, `ghcr.io`
  - **Observability (M4):** `kube-prometheus-stack` (Prometheus, Alertmanager, Grafana), Loki + Promtail
  - **Progressive Delivery & Chaos (M5–M6):** Flagger, Grafana `k6`, Chaos drills (`tc`/pod kills/eviction), MinIO backups

---

## Implemented Components (Milestone 1)

### Cluster & Ingress Layer
- **Declarative Cluster ([`infrastructure/cluster/k3d-config.yaml`](./infrastructure/cluster/k3d-config.yaml)):**
  - `1` server + `2` agent nodes (`rancher/k3s:v1.35.2-k3s1`).
  - Default k3s Traefik disabled (`--disable=traefik`) to avoid ingress conflicts.
  - Host ports `8880 -> 80` and `8443 -> 443` mapped via k3d's built-in `loadbalancer`.
  - Automatically updates `~/.kube/config` and switches context to `k3d-k3d-cluster`.
- **NGINX Ingress Controller ([`infrastructure/ingress-nginx/values.yaml`](./infrastructure/ingress-nginx/values.yaml)):**
  - Single-replica lean controller (`requests: 100m/90Mi`, `limits: 200m/180Mi`), `LoadBalancer` service, and `controller.metrics.enabled: true` for future Prometheus/Flagger scraping.

### Namespace Guardrails
- **App Namespace ([`infrastructure/namespaces/app-namespace.yaml`](./infrastructure/namespaces/app-namespace.yaml)):**
  - Dedicated `app` namespace.
  - **`ResourceQuota` (`app-resource-quota`):** Caps total namespace footprint at `requests: 1 CPU / 1Gi RAM`, `limits: 2 CPU / 2Gi RAM`, and `15` pods max.
  - **`LimitRange` (`app-limit-range`):** Enforces default container `requests` (`50m / 64Mi`), default `limits` (`250m / 256Mi`), and max per-container cap (`1 CPU / 1Gi`).

### Data Tier (PostgreSQL & Redis)
| Component | Manifest | Kind | Image | Resources (Req / Lim) | Hardening & Resilience |
| :--- | :--- | :--- | :--- | :--- | :--- |
| **PostgreSQL** | [`apps/base/postgres/postgres.yaml`](./apps/base/postgres/postgres.yaml) | `StatefulSet` + `ClusterIP` (`5432`) | `postgres:16-alpine` | `100m / 128Mi` → `500m / 384Mi` | `1Gi` `local-path` PVC (`PGDATA` subpath), non-root UID/GID/fsGroup `70`, `allowPrivilegeEscalation: false`, `pg_isready` liveness & readiness probes, credentials injected via `postgres-secret` (`envFrom`). |
| **Redis** | [`apps/base/redis/redis.yaml`](./apps/base/redis/redis.yaml) | `Deployment` + `ClusterIP` (`6379`) | `redis:7-alpine` | `50m / 64Mi` → `200m / 128Mi` | `--maxmemory 64mb --maxmemory-policy allkeys-lru` (prevents OOMKills & enables M6 eviction chaos drill), non-root UID `999`, `allowPrivilegeEscalation: false`, `redis-cli ping` probes. |

### Application Tier (Express.js API & Worker)
Both services are built from [`apps/src/Dockerfile`](./apps/src/Dockerfile) using a parameterized multi-stage build (`ARG SERVICE=api|worker`) on `node:22-alpine` running as non-root `node` (UID `1000`).

| Component | Manifest | Replicas | Port | Resources (Req / Lim) | Hardening & Graceful Shutdown |
| :--- | :--- | :--- | :--- | :--- | :--- |
| **API** | [`apps/base/api/api.yaml`](./apps/base/api/api.yaml) | `2` | `8080` (Svc `80` + Ingress `/`) | `50m / 64Mi` → `200m / 192Mi` | `runAsNonRoot` (UID `1000`), `readOnlyRootFilesystem: true`, `allowPrivilegeEscalation: false`, `capabilities.drop: [ALL]`, `enableServiceLinks: false`, `terminationGracePeriodSeconds: 30`. On `SIGTERM`, `/readyz` flips to `503` immediately and waits 5s for endpoint propagation before draining in-flight HTTP requests. |
| **Worker** | [`apps/base/worker/worker.yaml`](./apps/base/worker/worker.yaml) | `1` | `9090` (health/metrics) | `50m / 64Mi` → `200m / 192Mi` | Same container hardening as API. Polls Redis `jobs:queue` with `BRPOP`; on `SIGTERM`, finishes any in-flight job before exiting cleanly. |

### API Endpoints, Metrics & Fault Hooks
- **API Endpoints (`:8080`, exposed via Ingress at `http://127.0.0.1:8880`):**
  - `POST /api/jobs` — Inserts a job into PostgreSQL, pushes job ID to Redis `jobs:queue`, invalidates `jobs:latest`, returns `201`.
  - `GET /api/jobs` — Returns latest 20 jobs with 15s Redis caching (`X-Cache: HIT|MISS`, `X-App-Version`).
  - `GET /healthz` — Process-only liveness check (intentionally decoupled from DB/Redis to prevent cascading restart storms).
  - `GET /readyz` — Dependency readiness check (pings PostgreSQL + Redis, returns `503` during `SIGTERM` drain).
  - `GET /metrics` — Prometheus metrics (`http_requests_total`, `http_request_duration_seconds`, `jobs_enqueued_total`, `redis_cache_hits_total`, `redis_cache_misses_total`).
- **Worker Endpoints (`:9090`):**
  - `GET /healthz` & `GET /metrics` (`worker_jobs_processed_total`, `worker_job_duration_seconds`).
- **Built-in Canary/Chaos Fault Hooks (via env vars on `api`):**
  - `INJECT_ERROR_RATE` (float `0.0–1.0`, e.g. `0.15` for 15% HTTP 500s)
  - `INJECT_LATENCY_MS` (int ms, e.g. `800` for artificial latency)
  - `APP_VERSION` (string echoed in `X-App-Version` response header & JSON body)

---

## Milestone Roadmap

| Milestone | Scope | Status |
| :--- | :--- | :--- |
| **M1: Lean Local Cluster & App Baseline** | Multi-node `k3d` cluster, `ingress-nginx`, `ResourceQuota`/`LimitRange`, PostgreSQL `StatefulSet`, Redis, hardened Express.js API + Worker, end-to-end verified. | Completed |
| **M2: GitOps & Zero-Cost Secrets** | Kustomize (`base` + `overlays/local`), Mozilla SOPS + `age` encrypted secrets, FluxCD bootstrapped to GitHub (`clusters/local`). | In Progress |
| **M3: CI Security Gates & Auto Image Updates** | GitHub Actions (`Hadolint`, `Trivy`, `Gitleaks` → `ghcr.io`) + Flux Image Automation (`ImageRepository`, `ImagePolicy`, `ImageUpdateAutomation`). | Planned |
| **M4: SLO-Driven Observability** | Lean `kube-prometheus-stack` + Loki/Promtail (<1.5 GB RAM), Four Golden Signals dashboards, Alertmanager webhook alerts + SLO `PrometheusRule`s. | Planned |
| **M5: Automated Canary Rollouts** | Flagger + `ingress-nginx` + Prometheus + Grafana `k6` load tests; prove automated rollback on buggy v2 error/latency injection. | Planned |
| **M6: Chaos Drills, Backups & Postmortems** | Pod kills, network latency/packet loss, Redis eviction, DB connection saturation, automated PostgreSQL backups to MinIO with restore drill, blameless `POSTMORTEM.md` reports. | Planned |

---

## Repository Structure

```text
.
├── apps/
│   ├── base/                  # Base Kubernetes manifests
│   │   ├── api/api.yaml       # Express.js API Deployment, Service, Ingress
│   │   ├── worker/worker.yaml # Node.js Worker Deployment
│   │   ├── postgres/          # PostgreSQL StatefulSet + Service
│   │   └── redis/             # Redis Deployment + Service
│   ├── overlays/local/        # Environment-specific Kustomize overlays (M2)
│   └── src/                   # Express.js & Worker source + multi-stage Dockerfile
│       ├── src/api.js
│       ├── src/worker.js
│       ├── src/logger.js
│       ├── package.json
│       └── Dockerfile
├── clusters/local/            # FluxCD GitOps cluster bootstrap manifests (M2)
├── docs/postmortems/          # Blameless chaos drill postmortems (M6)
├── infrastructure/
│   ├── cluster/k3d-config.yaml # Declarative 3-node k3d cluster definition
│   ├── ingress-nginx/         # Lean Helm values for ingress-nginx
│   └── namespaces/            # app Namespace, ResourceQuota, LimitRange
├── load-tests/                # Grafana k6 load & canary test scripts (M5–M6)
├── scripts/                   # Helper automation scripts
└── PROGRESS.md                # Milestone & task progress tracker
```

---

## Quickstart (Local Setup)

### Prerequisites
- Native Linux Docker Engine (`docker context use default`)
- `k3d`, `kubectl`, `helm`, `curl`

### 1. Provision the `k3d` Cluster
```bash
k3d cluster create --config infrastructure/cluster/k3d-config.yaml
kubectl get nodes
```

### 2. Install `ingress-nginx` & Namespace Guardrails
```bash
helm repo add ingress-nginx https://kubernetes.github.io/ingress-nginx
helm repo update
helm upgrade --install ingress-nginx ingress-nginx/ingress-nginx \
  --namespace ingress-nginx --create-namespace \
  -f infrastructure/ingress-nginx/values.yaml

kubectl apply -f infrastructure/namespaces/app-namespace.yaml
```

### 3. Build & Import Local Express.js Microservice Images
```bash
docker build --build-arg SERVICE=api -t local/api:v1 ./apps/src
docker build --build-arg SERVICE=worker -t local/worker:v1 ./apps/src
k3d image import local/api:v1 local/worker:v1 -c k3d-cluster
```

### 4. Create Local PostgreSQL Secret & Deploy the Stack
*(Replaced by SOPS + `age` encrypted GitOps secrets in Milestone 2.)*
```bash
kubectl -n app create secret generic postgres-secret \
  --from-literal=POSTGRES_USER=appuser \
  --from-literal=POSTGRES_PASSWORD=changeme \
  --from-literal=POSTGRES_DB=appdb

kubectl apply -f apps/base/postgres/postgres.yaml
kubectl apply -f apps/base/redis/redis.yaml
kubectl apply -f apps/base/api/api.yaml
kubectl apply -f apps/base/worker/worker.yaml
```

### 5. Verify End-to-End Flow
```bash
# Check pod health
kubectl -n app get pods,svc,ingress

# Enqueue a job through ingress-nginx (port 8880)
curl -s -X POST http://127.0.0.1:8880/api/jobs \
  -H "Content-Type: application/json" \
  -d '{"payload":"hello-gitops"}'

# Verify the worker processed it (status: "done") and Redis caches subsequent reads
curl -i http://127.0.0.1:8880/api/jobs
```
