"use strict";

const express = require("express");
const { Pool } = require("pg");
const Redis = require("ioredis");
const client = require("prom-client");
const logger = require("./logger");

const PORT = Number(process.env.PORT || 8080);
const APP_VERSION = process.env.APP_VERSION || "v1";
const INJECT_ERROR_RATE = Number(process.env.INJECT_ERROR_RATE || 0);
const INJECT_LATENCY_MS = Number(process.env.INJECT_LATENCY_MS || 0);

// Prometheus metrics
const register = new client.Registry();
client.collectDefaultMetrics({ register });

const httpRequestsTotal = new client.Counter({
  name: "http_requests_total",
  help: "Total HTTP requests processed by the API.",
  labelNames: ["method", "path", "status"],
  registers: [register],
});

const httpRequestDuration = new client.Histogram({
  name: "http_request_duration_seconds",
  help: "HTTP request latency distribution.",
  labelNames: ["method", "path"],
  buckets: [0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1.0, 2.5],
  registers: [register],
});

const jobsEnqueuedTotal = new client.Counter({
  name: "jobs_enqueued_total",
  help: "Total background jobs enqueued to Redis.",
  registers: [register],
});

const redisCacheHits = new client.Counter({
  name: "redis_cache_hits_total",
  help: "Total Redis cache hits on GET /api/jobs.",
  registers: [register],
});

const redisCacheMisses = new client.Counter({
  name: "redis_cache_misses_total",
  help: "Total Redis cache misses on GET /api/jobs.",
  registers: [register],
});

const pool = new Pool({
  host: process.env.POSTGRES_HOST || "postgres",
  port: Number(process.env.POSTGRES_PORT || 5432),
  user: process.env.POSTGRES_USER || "appuser",
  password: process.env.POSTGRES_PASSWORD || "",
  database: process.env.POSTGRES_DB || "appdb",
  max: 10,
  idleTimeoutMillis: 30000,
  connectionTimeoutMillis: 2000,
});

const redis = new Redis({
  host: process.env.REDIS_HOST || "redis",
  port: Number(process.env.REDIS_PORT || 6379),
  connectTimeout: 2000,
  commandTimeout: 2000,
  maxRetriesPerRequest: 1,
});

redis.on("error", (err) => {
  logger.warn("redis client error", { error: err.message });
});

async function initSchema() {
  const ddl = `
    CREATE TABLE IF NOT EXISTS jobs (
      id BIGSERIAL PRIMARY KEY,
      payload TEXT NOT NULL,
      status TEXT NOT NULL DEFAULT 'queued',
      created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
      processed_at TIMESTAMPTZ
    );
  `;
  for (let attempt = 1; attempt <= 10; attempt++) {
    try {
      await pool.query(ddl);
      return;
    } catch (err) {
      logger.warn("waiting for postgres to initialize schema", {
        attempt,
        error: err.message,
      });
      await new Promise((r) => setTimeout(r, 2000));
    }
  }
  throw new Error("postgres not reachable after retries");
}

async function maybeInjectFault(res) {
  if (INJECT_LATENCY_MS > 0) {
    await new Promise((r) => setTimeout(r, INJECT_LATENCY_MS));
  }
  if (INJECT_ERROR_RATE > 0 && Math.random() < INJECT_ERROR_RATE) {
    logger.warn("injecting artificial 500 error", {
      version: APP_VERSION,
      rate: INJECT_ERROR_RATE,
    });
    res.setHeader("X-App-Version", APP_VERSION);
    res.status(500).json({ error: "injected fault" });
    return true;
  }
  return false;
}

let draining = false;

const app = express();
app.disable("x-powered-by");
app.use(express.json({ limit: "4kb" }));

// Request instrumentation middleware
app.use((req, res, next) => {
  const start = process.hrtime.bigint();
  res.on("finish", () => {
    const path = req.path;
    if (path !== "/metrics" && path !== "/healthz" && path !== "/readyz") {
      const durSec = Number(process.hrtime.bigint() - start) / 1e9;
      httpRequestsTotal.inc({
        method: req.method,
        path,
        status: String(res.statusCode),
      });
      httpRequestDuration.observe({ method: req.method, path }, durSec);
      logger.info("http_request", {
        method: req.method,
        path,
        status: res.statusCode,
        duration_ms: Number((durSec * 1000).toFixed(2)),
      });
    }
  });
  next();
});

// Liveness: process-only check (decoupled from DB/Redis to prevent cascading restart storms)
app.get("/healthz", (_req, res) => {
  res.status(200).send("ok\n");
});

// Readiness: checks Postgres + Redis and flips to 503 immediately on SIGTERM
app.get("/readyz", async (_req, res) => {
  if (draining) {
    return res.status(503).send("draining\n");
  }
  try {
    await pool.query("SELECT 1");
  } catch (err) {
    logger.warn("readiness check failed: postgres", { error: err.message });
    return res.status(503).send("postgres unavailable\n");
  }
  try {
    await redis.ping();
  } catch (err) {
    logger.warn("readiness check failed: redis", { error: err.message });
    return res.status(503).send("redis unavailable.\n");
  }
  return res.status(200).send("ready\n");
});

app.get("/metrics", async (_req, res) => {
  res.setHeader("Content-Type", register.contentType);
  res.status(200).send(await register.metrics());
});

app.post("/api/jobs", async (req, res) => {
  if (await maybeInjectFault(res)) return;

  const payload =
    req.body && typeof req.body.payload === "string"
      ? req.body.payload.trim()
      : "";
  if (!payload) {
    return res.status(400).json({ error: "invalid payload" });
  }

  try {
    const { rows } = await pool.query(
      `INSERT INTO jobs (payload, status) VALUES ($1, 'queued') RETURNING id, payload, status, created_at`,
      [payload],
    );
    const job = rows[0];

    await redis.lpush("jobs:queue", String(job.id));
    await redis.del("jobs:latest").catch(() => {});
    jobsEnqueuedTotal.inc();

    res.setHeader("X-App-Version", APP_VERSION);
    return res.status(201).json({ version: APP_VERSION, job });
  } catch (err) {
    logger.error("failed to create/enqueue job", { error: err.message });
    return res.status(500).json({ error: "internal error" });
  }
});

app.get("/api/jobs", async (_req, res) => {
  if (await maybeInjectFault(res)) return;

  try {
    const cached = await redis.get("jobs:latest").catch(() => null);
    if (cached) {
      redisCacheHits.inc();
      res.setHeader("Content-Type", "application/json");
      res.setHeader("X-App-Version", APP_VERSION);
      res.setHeader("X-Cache", "HIT");
      return res.status(200).send(cached);
    }
    redisCacheMisses.inc();

    const { rows } = await pool.query(
      `SELECT id, payload, status, created_at FROM jobs ORDER BY id DESC LIMIT 20`,
    );
    const body = JSON.stringify({ version: APP_VERSION, jobs: rows });
    await redis.set("jobs:latest", body, "EX", 15).catch(() => {});

    res.setHeader("Content-Type", "application/json");
    res.setHeader("X-App-Version", APP_VERSION);
    res.setHeader("X-Cache", "MISS");
    return res.status(200).send(body);
  } catch (err) {
    logger.error("failed to list jobs", { error: err.message });
    return res.status(500).json({ error: "database error" });
  }
});

async function start() {
  await initSchema();

  const server = app.listen(PORT, () => {
    logger.info("api server starting", { port: PORT, version: APP_VERSION });
  });

  const shutdown = (signal) => {
    logger.info("received shutdown signal, draining connections", { signal });
    draining = true;
    // Allow 5s for kube-proxy / ingress-nginx endpoint removal before closing sockets
    setTimeout(() => {
      server.close(async () => {
        await Promise.allSettled([pool.end(), redis.quit()]);
        logger.info("api server stopped cleanly");
        process.exit(0);
      });
    }, 5000);
  };

  process.on("SIGTERM", () => shutdown("SIGTERM"));
  process.on("SIGINT", () => shutdown("SIGINT"));
}

if (require.main === module) {
  start().catch((err) => {
    logger.error("api startup failed", { error: err.message });
    process.exit(1);
  });
}

module.exports = { app };
