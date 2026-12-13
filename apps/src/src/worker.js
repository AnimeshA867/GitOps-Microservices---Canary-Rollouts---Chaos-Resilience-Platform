'use strict';

const http = require('http');
const { Pool } = require('pg');
const Redis = require('ioredis');
const client = require('prom-client');
const logger = require('./logger');

const METRICS_PORT = Number(process.env.METRICS_PORT || 9090);

const register = new client.Registry();
client.collectDefaultMetrics({ register });

const workerJobsProcessed = new client.Counter({
  name: 'worker_jobs_processed_total',
  help: 'Total background jobs processed by the worker.',
  labelNames: ['result'],
  registers: [register],
});

const workerJobDuration = new client.Histogram({
  name: 'worker_job_duration_seconds',
  help: 'Time taken to process a single background job.',
  buckets: [0.01, 0.05, 0.1, 0.25, 0.5, 1.0, 2.5],
  registers: [register],
});

const pool = new Pool({
  host: process.env.POSTGRES_HOST || 'postgres',
  port: Number(process.env.POSTGRES_PORT || 5432),
  user: process.env.POSTGRES_USER || 'appuser',
  password: process.env.POSTGRES_PASSWORD || '',
  database: process.env.POSTGRES_DB || 'appdb',
  max: 5,
  idleTimeoutMillis: 30000,
  connectionTimeoutMillis: 2000,
});

const redis = new Redis({
  host: process.env.REDIS_HOST || 'redis',
  port: Number(process.env.REDIS_PORT || 6379),
  connectTimeout: 2000,
  maxRetriesPerRequest: null,
});

redis.on('error', (err) => {
  logger.warn('redis worker client error', { error: err.message });
});

async function processJob(jobId) {
  const start = process.hrtime.bigint();
  try {
    // Simulate brief work (25ms)
    await new Promise((r) => setTimeout(r, 25));
    await pool.query(
      `UPDATE jobs SET status = 'done', processed_at = NOW() WHERE id = $1`,
      [jobId]
    );
    await redis.del('jobs:latest').catch(() => {});

    const durSec = Number(process.hrtime.bigint() - start) / 1e9;
    workerJobDuration.observe(durSec);
    workerJobsProcessed.inc({ result: 'success' });
    logger.info('job_processed', { job_id: jobId, duration_ms: Number((durSec * 1000).toFixed(2)) });
  } catch (err) {
    const durSec = Number(process.hrtime.bigint() - start) / 1e9;
    workerJobDuration.observe(durSec);
    workerJobsProcessed.inc({ result: 'error' });
    logger.error('failed to mark job done', { job_id: jobId, error: err.message });
  }
}

async function start() {
  let shuttingDown = false;

  const metricsServer = http.createServer(async (req, res) => {
    if (req.method === 'GET' && req.url === '/healthz') {
      res.writeHead(200, { 'Content-Type': 'text/plain' });
      return res.end('ok\n');
    }
    if (req.method === 'GET' && req.url === '/metrics') {
      res.writeHead(200, { 'Content-Type': register.contentType });
      return res.end(await register.metrics());
    }
    res.writeHead(404);
    res.end('not found\n');
  });

  metricsServer.listen(METRICS_PORT, () => {
    logger.info('worker metrics server starting', { port: METRICS_PORT });
  });

  const onShutdown = (signal) => {
    logger.info('worker received shutdown signal, finishing in-flight job', { signal });
    shuttingDown = true;
  };
  process.on('SIGTERM', () => onShutdown('SIGTERM'));
  process.on('SIGINT', () => onShutdown('SIGINT'));

  logger.info('background worker started, listening on jobs:queue');

  while (!shuttingDown) {
    try {
      const res = await redis.brpop('jobs:queue', 2);
      if (!res || res.length < 2) continue;

      const jobId = Number.parseInt(res[1], 10);
      if (Number.isNaN(jobId)) {
        logger.warn('invalid job id in queue', { raw: res[1] });
        continue;
      }
      await processJob(jobId);
    } catch (err) {
      if (!shuttingDown) {
        logger.warn('redis brpop error, retrying', { error: err.message });
        await new Promise((r) => setTimeout(r, 1000));
      }
    }
  }

  logger.info('worker exiting cleanly');
  metricsServer.close();
  await Promise.allSettled([pool.end(), redis.quit()]);
  process.exit(0);
}

if (require.main === module) {
  start().catch((err) => {
    logger.error('worker crashed', { error: err.message });
    process.exit(1);
  });
}

module.exports = { processJob };
