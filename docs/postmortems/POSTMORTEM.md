# Blameless Postmortems — Chaos Resilience & Disaster Recovery Drills (Milestone 6)

- **Date:** 2026-12-19 (UTC)
- **Environment:** Local 3-node `k3d` cluster (`1` server + `2` agents, `rancher/k3s:v1.35.2-k3s1`), namespace `app` (Express.js `api-primary` x2, `worker` x1, PostgreSQL `16-alpine` `StatefulSet`, Redis `7-alpine`), `ingress-nginx`, `Flagger`, `Prometheus + Alertmanager → Discord`, `Grafana + Loki`, `MinIO` S3 backup store.
- **Load Generator:** Grafana `k6` (`load-tests/canary-load.js` — 70% `GET /api/jobs`, 30% `POST /api/jobs`).
- **Philosophy:** Blameless—every failure mode below was injected intentionally to expose real system limits, validate SLO alerting, and generate concrete hardening action items.

---

## Drill 1: Abrupt Pod Kill (`api-primary`)

### Summary & Blast Radius
- **Injection:** `./scripts/chaos-drills.sh pod-kill` (`kubectl delete pod -n app <api-primary-pod> --grace-period=0 --force`) under active `k6` load.
- **Blast Radius:** Limited to in-flight TCP connections on the terminated pod (~1–2s window until `ingress-nginx` / `kube-proxy` removed the stale endpoint). The second `api-primary` replica continued serving traffic cleanly.

### Timeline (UTC)
- **T+0s:** Forced deletion of 1 of 2 `api-primary` pods (`--grace-period=0 --force`, simulating kernel panic / host OOMKill).
- **T+2s:** ReplicaSet controller scheduled a replacement pod onto an available worker node.
- **T+7s–12s:** Replacement pod passed `/readyz` (PostgreSQL + Redis pings) and rejoined `service/api-primary` endpoints (`2/2 Ready`).

### Root Cause & Detection
- **Why impact stayed minimal:** `replicas: 2` + strict `/readyz` readiness probe prevented traffic from hitting the new pod before DB/Redis pools initialized.
- **Gap exposed:** Without a `PodDisruptionBudget` (`minAvailable: 1`) and `podAntiAffinity`, both `api-primary` pods could be scheduled on the same worker node and go down together during a node drain or crash.

### Action Items
- [ ] Add a `PodDisruptionBudget` (`minAvailable: 1`) for `api-primary`.
- [ ] Add `topologySpreadConstraints` / `podAntiAffinity` across `k3d-k3d-cluster-agent-0` and `agent-1`.

---

## Drill 2: Network Latency & Packet Loss (`net-chaos`)

### Summary & Blast Radius
- **Injection:** `./scripts/chaos-drills.sh net-chaos` (`400ms ± 50ms` delay + `15%` packet loss on `k3d-k3d-cluster-agent-0` via `tc netem`, or `800ms` latency fallback) for 45s under `k6` load.
- **Blast Radius:** Elevated tail latency (`p95`/`p99` > `500ms`) for traffic hitting pods on the degraded node; TCP retransmissions caused sporadic request timeouts.

### Timeline (UTC)
- **T+0s:** Latency + packet loss injected on `agent-0` (`eth0`).
- **T+30s:** Prometheus scraped elevated `http_request_duration_seconds_bucket` histograms; Grafana **Four Golden Signals** Latency panel crossed the `500ms` orange SLO line.
- **T+45s:** `tc qdisc del` cleanup ran automatically via `trap`; p95/p99 latency returned to baseline (<`30ms`) within one scrape cycle.

### Root Cause & Detection
- **What worked:** Application histogram metrics (`http_request_duration_seconds`) and Grafana p95/p99 panels surfaced latency degradation immediately; `APIHighP95Latency` (`> 0.5s` for `2m`) is tuned to page Discord on sustained latency breaches without false-paging on sub-minute blips.
- **Gap exposed:** `ingress-nginx` has no per-upstream retry/circuit-breaker tuning configured for transient packet loss.

### Action Items
- [ ] Configure `nginx.ingress.kubernetes.io/proxy-next-upstream-tries` and explicit upstream timeouts on `Ingress/api` so transient single-pod packet drops retry cleanly against the healthy replica.

---

## Drill 3: Redis Memory Exhaustion & LRU Eviction (`redis-eviction`)

### Summary & Blast Radius
- **Injection:** `./scripts/chaos-drills.sh redis-eviction` wrote ~75 MB of dummy keys into Redis (`maxmemory=64mb`, `maxmemory-policy=allkeys-lru`) under active `k6` load.
- **Blast Radius:** Cache hit rate dropped (`X-Cache: MISS`), increasing read query load on PostgreSQL—**zero HTTP 5xx errors and zero Redis OOMKills**.

### Timeline (UTC)
- **T+0s:** Baseline `evicted_keys:0`. Flooded Redis with 750 × 100 KB blobs.
- **T+10s:** Redis hit `64mb` cap and actively evicted cold keys (`evicted_keys > 0`), keeping container RSS safely below its `128Mi` Kubernetes memory limit.
- **T+15s:** `GET /api/jobs` returned `HTTP 200` with `X-Cache: MISS` (graceful fallback to PostgreSQL).
- **T+20s:** `FLUSHDB` cleared chaos keys; cache hit rate recovered on subsequent `GET /api/jobs` calls.

### Root Cause & Detection
- **What worked:** Explicit `--maxmemory 64mb --maxmemory-policy allkeys-lru` prevented Redis from hitting its `128Mi` cgroup limit and entering `OOMKilled` `CrashLoopBackOff`, and `api.js` caught cache misses cleanly without failing requests.
- **Gap exposed:** Redis currently shares a single instance for both **cache** (`jobs:latest`) and **job queue** (`jobs:queue`)—under extreme `allkeys-lru` eviction, a hot cache storm could theoretically evict unread `jobs:queue` items!

### Action Items
- [ ] Separate cache vs. queue eviction policies in production (use `volatile-lru` so only keys with a TTL like `jobs:latest` are eligible for eviction, never persistent `jobs:queue` lists).

---

## Drill 4: PostgreSQL Connection Pool Saturation (`db-saturation`)

### Summary & Blast Radius
- **Injection:** `./scripts/chaos-drills.sh db-saturation` opened `max_connections - 5` concurrent `pg_sleep(30)` sessions on `postgres-0` under active `k6` load.
- **Blast Radius:** **High.** PostgreSQL hit `max_connections` (`100`) and rejected all new client connections with:
  `FATAL: sorry, too many clients already`
  API `POST /api/jobs` returned HTTP `500`, `/readyz` returned HTTP `503` (removing pods from Service endpoints), and even administrative `psql` commands during the concurrent restore drill failed with exit code `2` (`11:22:20Z`).

### Timeline (UTC)
- **11:21:40Z:** Connection saturation injected (`pg_sleep(30)` flood against `postgres-0`).
- **11:22:15Z:** `postgres-0` reached `max_connections`; new connections failed with `FATAL: sorry, too many clients already`.
- **11:22:20Z:** Concurrent administrative `psql` (`DROP TABLE` step in `restore-drill.sh`) also rejected—proving superuser/admin reserve was exhausted.
- **11:22:50Z:** `pg_sleep(30)` sessions exited; `api-primary` `/readyz` recovered to `200 OK` automatically without pod restarts.

### Root Cause & Detection
- **Root Cause:** Direct app-to-Postgres connections with no connection multiplexer (`PgBouncer`), and `superuser_reserved_connections` (default `3`) was also consumed because the app and admin both connected as the same `appuser` superuser role!
- **What worked:** `/healthz` stayed decoupled from Postgres so Kubernetes did **not** trigger a cascading restart storm on `api-primary` pods; `/readyz` accurately reported `503` while DB was saturated.

### Action Items
- [ ] Introduce a least-privilege non-superuser DB role for `api`/`worker` so `superuser_reserved_connections` stays free for emergency DBA/restore operations.
- [ ] Add `PgBouncer` (transaction pooling) in front of PostgreSQL before scaling `api` replicas beyond `5–10`.
- [ ] Add a `PrometheusRule` alert on PostgreSQL connection utilization (`> 80%` of `max_connections`).

---

## Drill 5: Catastrophic Table Loss & MinIO S3 Restore Drill (`restore-drill.sh`)

### Summary & Blast Radius
- **Injection:** `./scripts/restore-drill.sh` triggered an on-demand `CronJob/postgres-backup` run to MinIO (`s3://pg-backups/`), then executed `DROP TABLE jobs;` + flushed Redis cache while live `k6` traffic was running, and restored from MinIO S3.
- **Blast Radius:** Full loss of `jobs` table (`0` rows) for **12 seconds** (measured RTO).
- **Backup Artifact Verified:** `s3://pg-backups/appdb-20261219T112507Z.sql.gz`

### Measured Recovery Results (2026-12-19 11:25 UTC)
| Metric | Measured Value |
| :--- | :--- |
| **Pre-drill row count** | `6,555` rows |
| **Post-loss row count** | `0` rows (`DROP TABLE jobs`) |
| **Restored row count** | `6,564` rows *(+9 rows written by live `k6` traffic between pre-check and `pg_dump` snapshot)* |
| **Measured RTO** | **`12 seconds`** |
| **Data Loss (RPO vs. snapshot)** | `0` rows lost from backup snapshot |

### Timeline (UTC)
- **11:25:05Z:** Pre-drill count recorded (`6,555` rows); triggered `job/manual-backup-1797679505` from `cronjob/postgres-backup`.
- **11:25:07Z:** `pg_dump | gzip` uploaded `s3://pg-backups/appdb-20261219T112507Z.sql.gz` to MinIO (`Backup Job succeeded`).
- **11:25:18Z:** Simulated catastrophic data loss (`DROP TABLE jobs;` + `redis-cli DEL jobs:latest`).
- **11:25:19Z:** Started restore timer—fetched latest `.sql.gz` from MinIO via `amazon/aws-cli:2.44.5`, piped through `gunzip | psql -v ON_ERROR_STOP=1` into `postgres-0`, invalidated Redis cache.
- **11:25:31Z:** Restore completed in **`12s`** with **`6,564` rows** verified in PostgreSQL.

### Findings & Action Items
- **Real finding caught during drill:** Under live concurrent `k6` writes, `6,564 > 6,555` caused the initial strict `-ne` check in `restore-drill.sh` to flag a false mismatch. Updated `scripts/restore-drill.sh` to assert `POST_COUNT >= PRE_COUNT`.
- [ ] Add a `CronJob` backup-failure alert (`kube_job_status_failed{namespace="app",job_name=~"postgres-backup.*"} > 0`) to `prometheus-rules.yaml` so a silent backup failure pages Discord immediately.
- [ ] Configure S3 lifecycle retention on MinIO bucket `pg-backups` (e.g., expire dumps older than 7 days) so the `1Gi` PVC never fills up.
