#!/usr/bin/env bash
set -euo pipefail

NAMESPACE="app"
MINIO_ENDPOINT="http://minio-service.minio.svc.cluster.local:9000"
BUCKET="pg-backups"
JOB_NAME="manual-backup-$(date -u +%s)"

echo "=== [1/5] Checking pre-drill PostgreSQL row count ==="
PRE_COUNT=$(kubectl exec -n "${NAMESPACE}" postgres-0 -- sh -c \
  'psql -U "$POSTGRES_USER" -d "$POSTGRES_DB" -tAc "SELECT count(*) FROM jobs;"')
echo "Pre-drill jobs count: ${PRE_COUNT}"
if [[ "${PRE_COUNT}" -eq 0 ]]; then
  echo "Inserting 3 seed jobs via API before backup..."
  for i in 1 2 3; do
    curl -fsS -X POST http://127.0.0.1:8880/api/jobs \
      -H "Content-Type: application/json" \
      -d "{\"payload\":\"restore-drill-seed-${i}\"}" >/dev/null
  done
  sleep 2
  PRE_COUNT=$(kubectl exec -n "${NAMESPACE}" postgres-0 -- sh -c \
    'psql -U "$POSTGRES_USER" -d "$POSTGRES_DB" -tAc "SELECT count(*) FROM jobs;"')
  echo "Updated pre-drill jobs count: ${PRE_COUNT}"
fi

echo "=== [2/5] Triggering on-demand backup Job (${JOB_NAME}) ==="
kubectl create job --from=cronjob/postgres-backup "${JOB_NAME}" -n "${NAMESPACE}"
kubectl wait --for=condition=complete --timeout=120s "job/${JOB_NAME}" -n "${NAMESPACE}"
echo "Backup Job succeeded."

echo "=== [3/5] Simulating catastrophic data loss (DROP TABLE jobs) ==="
kubectl exec -n "${NAMESPACE}" postgres-0 -- sh -c \
  'psql -U "$POSTGRES_USER" -d "$POSTGRES_DB" -c "DROP TABLE jobs;"'
kubectl exec -n "${NAMESPACE}" deploy/redis -- redis-cli DEL jobs:latest >/dev/null || true

echo "=== [4/5] Restoring latest backup from MinIO (measuring RTO) ==="
START_TS=$(date +%s)

AWS_USER=$(kubectl get secret minio-backup-secret -n "${NAMESPACE}" -o jsonpath='{.data.MINIO_ROOT_USER}' | base64 -d)
AWS_PASS=$(kubectl get secret minio-backup-secret -n "${NAMESPACE}" -o jsonpath='{.data.MINIO_ROOT_PASSWORD}' | base64 -d)

LATEST_KEY=$(kubectl run -n "${NAMESPACE}" --rm -i --restart=Never --quiet "s3-list-$(date +%s)" \
  --image=amazon/aws-cli:2.44.5 \
  --env="AWS_ACCESS_KEY_ID=${AWS_USER}" \
  --env="AWS_SECRET_ACCESS_KEY=${AWS_PASS}" \
  --env="AWS_DEFAULT_REGION=us-east-1" \
  --command -- sh -c \
  "aws --endpoint-url '${MINIO_ENDPOINT}' s3 ls 's3://${BUCKET}/' | sort | tail -n 1 | awk '{print \$4}'")

echo "Restoring object: s3://${BUCKET}/${LATEST_KEY}"

kubectl run -n "${NAMESPACE}" --rm -i --restart=Never --quiet "s3-fetch-$(date +%s)" \
  --image=amazon/aws-cli:2.44.5 \
  --env="AWS_ACCESS_KEY_ID=${AWS_USER}" \
  --env="AWS_SECRET_ACCESS_KEY=${AWS_PASS}" \
  --env="AWS_DEFAULT_REGION=us-east-1" \
  --command -- sh -c \
  "aws --endpoint-url '${MINIO_ENDPOINT}' s3 cp 's3://${BUCKET}/${LATEST_KEY}' -" \
  | gunzip \
  | kubectl exec -i -n "${NAMESPACE}" postgres-0 -- sh -c 'psql -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB"' >/dev/null

kubectl exec -n "${NAMESPACE}" deploy/redis -- redis-cli DEL jobs:latest >/dev/null || true
END_TS=$(date +%s)
RTO=$((END_TS - START_TS))

echo "=== [5/5] Verifying restored data ==="
POST_COUNT=$(kubectl exec -n "${NAMESPACE}" postgres-0 -- sh -c \
  'psql -U "$POSTGRES_USER" -d "$POSTGRES_DB" -tAc "SELECT count(*) FROM jobs;"')

echo ""
echo "================ RESTORE DRILL SUMMARY ================"
echo "Backup Object  : s3://${BUCKET}/${LATEST_KEY}"
echo "Pre-loss rows  : ${PRE_COUNT}"
echo "Post-loss rows : 0 (table dropped)"
echo "Restored rows  : ${POST_COUNT}"
echo "Measured RTO   : ${RTO}s"
echo "======================================================="

if [[ "${POST_COUNT}" -lt "${PRE_COUNT}" ]]; then
  echo "ERROR: Restored fewer rows (${POST_COUNT}) than pre-drill count (${PRE_COUNT})!" >&2
  exit 1
fi

echo "PASS: Restore drill verified cleanly."
