# Platform Build Progress

- [x] **M1: Lean Local Cluster & App Baseline**
  - [x] Task 1.1: Cluster runtime decision (`k3d`) & multi-node declarative cluster config
  - [x] Task 1.2: Ingress Controller (`ingress-nginx`), namespaces, & `ResourceQuota` / `LimitRange`
  - [x] Task 1.3a: Data tier — PostgreSQL (`StatefulSet` + PVC + `Secret`) & Redis (`Deployment` + `maxmemory`)
  - [x] Task 1.3b (Step 1): Express.js API + background worker source, Prometheus metrics, fault hooks, & Node 22 Alpine Dockerfile
  - [x] Task 1.3b (Step 2): K8s Deployments, Service, & Ingress for API + worker (end-to-end verified)
- [x] **M2: GitOps (FluxCD) & Zero-Cost Secrets (SOPS + `age`)**
  - [x] Task 2.1: Kustomize structure (`apps/base` + `apps/overlays/local`) & SOPS + `age` encrypted PostgreSQL secret
  - [x] Task 2.2: Bootstrap FluxCD to GitHub (`clusters/local`) with SOPS decryption enabled
- [x] **M3: CI Security Gates & Automated Image Updates**
  - [x] Task 3.1: GitHub Actions CI pipeline (Hadolint, Gitleaks, Trivy fail on HIGH/CRITICAL, build & push `api`/`worker` to `ghcr.io`)
  - [x] Task 3.2: Flux Image Automation (`ImageRepository`, `ImagePolicy`, `ImageUpdateAutomation`) auto-committing new image tags to Git
- [ ] **M4: SLO-Driven Observability (Prometheus, Alertmanager, Grafana, Loki)**
  - [x] Task 4.1: Lean `kube-prometheus-stack` + Loki/Promtail via Flux `HelmRelease` (<1.5 GB RAM, 24h retention)
  - [ ] Task 4.2: Four Golden Signals Grafana dashboard, SLO `PrometheusRule` alerts, & Alertmanager webhook routing (Discord / ntfy.sh / Telegram)
- [ ] **M5: Automated Canary Rollouts (Flagger + k6)**
- [ ] **M6: Chaos Drills, Backups (MinIO), & Blameless Postmortems**
