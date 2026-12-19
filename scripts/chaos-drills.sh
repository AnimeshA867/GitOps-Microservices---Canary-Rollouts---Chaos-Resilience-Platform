#!/usr/bin/env bash
set -euo pipefail

NAMESPACE="app"
API_URL="${API_URL:-http://127.0.0.1:8880}"
TARGET_NODE="${TARGET_NODE:-k3d-k3d-cluster-agent-0}"

ts() { date -u +"%Y-%m-%dT%H:%M:%SZ"; }

usage() {
  cat <<EOF
Usage: $0 <drill>

Drills (run 'k6 run load-tests/canary-load.js' in another terminal during each drill):
  pod-kill         Force-kill one api-primary pod and measure K8s self-healing time
  net-chaos        Inject 400ms latency + 15% packet loss on ${TARGET_NODE} for 45s (auto-cleans via trap)
  redis-eviction   Fill Redis past its 64mb maxmemory to trigger real allkeys-lru evictions
  db-saturation    Exhaust PostgreSQL max_connections for 30s to test pool saturation & alerting
  all              Run all 4 drills sequentially with 20s cooldown between drills
EOF
  exit 1
}

drill_pod_kill() {
  echo "============================================================"
  echo "[$(ts)] DRILL 1: Abrupt Pod Kill (api-primary)"
  echo "============================================================"
  local pod
  pod=$(kubectl get pod -n "${NAMESPACE}" -l app=api-primary -o jsonpath='{.items[0].metadata.name}')
  echo "[$(ts)] Target pod: ${pod}"

  local start_s
  start_s=$(date +%s)
  kubectl delete pod "${pod}" -n "${NAMESPACE}" --grace-period=0 --force

  echo "[$(ts)] Waiting for api-primary rollout to return to 2/2 Ready..."
  kubectl rollout status deploy/api-primary -n "${NAMESPACE}" --timeout=90s
  local end_s
  end_s=$(date +%s)

  echo "[$(ts)] DRILL 1 COMPLETE — Recovery time: $((end_s - start_s))s"
  kubectl get pods -n "${NAMESPACE}" -l app=api-primary
}

drill_net_chaos() {
  echo "============================================================"
  echo "[$(ts)] DRILL 2: Network Latency (400ms) + Packet Loss (15%)"
  echo "============================================================"

  cleanup_net() {
    echo "[$(ts)] Removing tc netem qdisc from ${TARGET_NODE}..."
    docker exec "${TARGET_NODE}" tc qdisc del dev eth0 root 2>/dev/null || true
  }
  trap cleanup_net RETURN INT TERM

  if docker exec "${TARGET_NODE}" which tc >/dev/null 2>&1; then
    echo "[$(ts)] Injecting 400ms (+/-50ms) delay + 15% packet loss on ${TARGET_NODE} eth0 for 45s..."
    docker exec "${TARGET_NODE}" tc qdisc replace dev eth0 root netem delay 400ms 50ms loss 15%
    sleep 45
    cleanup_net
    trap - RETURN INT TERM
    echo "[$(ts)] DRILL 2 COMPLETE — Network restored on ${TARGET_NODE}."
  else
    echo "[$(ts)] 'tc' not present in ${TARGET_NODE}; falling back to pod-level latency injection (800ms) on api-primary for 45s..."
    kubectl set env deploy/api-primary -n "${NAMESPACE}" INJECT_LATENCY_MS=800
    kubectl rollout status deploy/api-primary -n "${NAMESPACE}" --timeout=90s
    sleep 45
    kubectl set env deploy/api-primary -n "${NAMESPACE}" INJECT_LATENCY_MS=0
    kubectl rollout status deploy/api-primary -n "${NAMESPACE}" --timeout=90s
    echo "[$(ts)] DRILL 2 COMPLETE — Latency reset to 0ms."
  fi
}

drill_redis_eviction() {
  echo "============================================================"
  echo "[$(ts)] DRILL 3: Redis Memory Exhaustion & LRU Eviction (64mb cap)"
  echo "============================================================"

  local before_evicted
  before_evicted=$(kubectl exec -n "${NAMESPACE}" deploy/redis -- redis-cli INFO stats | grep evicted_keys | tr -d '\r')
  echo "[$(ts)] Before: ${before_evicted}"

  echo "[$(ts)] Writing ~75 MB of keys into Redis (maxmemory=64mb, policy=allkeys-lru)..."
  kubectl exec -n "${NAMESPACE}" deploy/redis -- sh -c '
    VAL=$(head -c 102400 /dev/zero | tr "\0" "A")
    i=1
    while [ "$i" -le 750 ]; do
      redis-cli SET "chaos:blob:$i" "$VAL" >/dev/null
      i=$((i + 1))
    done
  '

  local after_stats mem_used
  after_stats=$(kubectl exec -n "${NAMESPACE}" deploy/redis -- redis-cli INFO stats | grep evicted_keys | tr -d '\r')
  mem_used=$(kubectl exec -n "${NAMESPACE}" deploy/redis -- redis-cli INFO memory | grep used_memory_human | tr -d '\r')
  echo "[$(ts)] After : ${after_stats} | ${mem_used}"

  echo "[$(ts)] Verifying API gracefully falls back to PostgreSQL (expect HTTP 200, X-Cache: MISS)..."
  curl -sS -D - -o /dev/null "${API_URL}/api/jobs" | grep -iE "HTTP/|X-Cache:|X-App-Version:"

  echo "[$(ts)] Cleaning up chaos keys from Redis..."
  kubectl exec -n "${NAMESPACE}" deploy/redis -- redis-cli FLUSHDB >/dev/null
  echo "[$(ts)] DRILL 3 COMPLETE — Redis flushed and healthy."
}

drill_db_saturation() {
  echo "============================================================"
  echo "[$(ts)] DRILL 4: PostgreSQL Connection Pool Saturation (30s)"
  echo "============================================================"

  local max_conn
  max_conn=$(kubectl exec -n "${NAMESPACE}" postgres-0 -- sh -c \
    'psql -U "$POSTGRES_USER" -d "$POSTGRES_DB" -tAc "SHOW max_connections;"')
  local flood=$((max_conn - 5))
  echo "[$(ts)] PostgreSQL max_connections=${max_conn}; opening ${flood} concurrent 30s sessions..."

  kubectl exec -n "${NAMESPACE}" postgres-0 -- sh -c "
    i=1
    while [ \$i -le ${flood} ]; do
      psql -U \"\$POSTGRES_USER\" -d \"\$POSTGRES_DB\" -c 'SELECT pg_sleep(30);' >/dev/null 2>&1 &
      i=\$((i + 1))
    done
    sleep 5
    echo 'Active connections:' \$(psql -U \"\$POSTGRES_USER\" -d \"\$POSTGRES_DB\" -tAc 'SELECT count(*) FROM pg_stat_activity;' 2>/dev/null || echo 'SATURATED')
    wait
  "

  echo "[$(ts)] Probing API /readyz after connection release..."
  curl -sS -i "${API_URL}/readyz" | head -n 5
  echo "[$(ts)] DRILL 4 COMPLETE — All saturation sessions closed."
}

case "${1:-}" in
  pod-kill)       drill_pod_kill ;;
  net-chaos)      drill_net_chaos ;;
  redis-eviction) drill_redis_eviction ;;
  db-saturation)  drill_db_saturation ;;
  all)
    drill_pod_kill; sleep 20
    drill_net_chaos; sleep 20
    drill_redis_eviction; sleep 20
    drill_db_saturation
    ;;
  *) usage ;;
esac
