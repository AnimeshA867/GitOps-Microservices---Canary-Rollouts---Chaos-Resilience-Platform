# Platform Build Progress

- [ ] **M1: Lean Local Cluster & App Baseline**
  - [x] Task 1.1: Cluster runtime decision (`k3d`) & multi-node declarative cluster config
  - [x] Task 1.2: Ingress Controller (`ingress-nginx`), namespaces, & `ResourceQuota` / `LimitRange`
  - [x] Task 1.3a: Data tier — PostgreSQL (`StatefulSet` + PVC + `Secret`) & Redis (`Deployment` + `maxmemory`)
  - [x] Task 1.3b (Step 1): Go API + background worker source, Prometheus metrics, fault hooks, & distroless Dockerfiles
  - [ ] Task 1.3b (Step 2): K8s Deployments, Service, & Ingress for API + worker (end-to-end verified)
- [ ] **M2: GitOps (FluxCD) & Zero-Cost Secrets (SOPS + `age`)**
- [ ] **M3: CI Security Gates & Automated Image Updates**
- [ ] **M4: SLO-Driven Observability (Prometheus, Alertmanager, Grafana, Loki)**
  - [ ] Alertmanager + webhook alerting (Discord / ntfy.sh / Telegram) + SLO `PrometheusRule` alerts
- [ ] **M5: Automated Canary Rollouts (Flagger + k6)**
- [ ] **M6: Chaos Drills, Backups (MinIO), & Blameless Postmortems**
