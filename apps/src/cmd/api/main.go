package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"

	_ "github.com/lib/pq"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/redis/go-redis/v9"
)

type Job struct {
	ID        int64     `json:"id"`
	Payload   string    `json:"payload"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"created_at"`
}

var (
	httpRequestsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "http_requests_total",
		Help: "Total HTTP requests processed by the API.",
	}, []string{"method", "path", "status"})

	httpRequestDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "http_request_duration_seconds",
		Help:    "HTTP request latency distribution.",
		Buckets: []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1.0, 2.5},
	}, []string{"method", "path"})

	jobsEnqueuedTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "jobs_enqueued_total",
		Help: "Total background jobs enqueued to Redis.",
	})

	redisCacheHits = promauto.NewCounter(prometheus.CounterOpts{
		Name: "redis_cache_hits_total",
		Help: "Total Redis cache hits on GET /api/jobs.",
	})

	redisCacheMisses = promauto.NewCounter(prometheus.CounterOpts{
		Name: "redis_cache_misses_total",
		Help: "Total Redis cache misses on GET /api/jobs.",
	})
)

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(logger)

	port := getEnv("PORT", "8080")
	appVersion := getEnv("APP_VERSION", "v1")
	injectErrorRate := getEnvFloat("INJECT_ERROR_RATE", 0.0)
	injectLatencyMs := getEnvInt("INJECT_LATENCY_MS", 0)

	dsn := fmt.Sprintf(
		"host=%s port=%s user=%s password=%s dbname=%s sslmode=disable",
		getEnv("POSTGRES_HOST", "postgres"),
		getEnv("POSTGRES_PORT", "5432"),
		getEnv("POSTGRES_USER", "appuser"),
		getEnv("POSTGRES_PASSWORD", ""),
		getEnv("POSTGRES_DB", "appdb"),
	)

	db, err := sql.Open("postgres", dsn)
	if err != nil {
		logger.Error("failed to open postgres connection", "error", err)
		os.Exit(1)
	}
	defer db.Close()
	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(5 * time.Minute)

	rdb := redis.NewClient(&redis.Options{
		Addr:         fmt.Sprintf("%s:%s", getEnv("REDIS_HOST", "redis"), getEnv("REDIS_PORT", "6379")),
		DialTimeout:  2 * time.Second,
		ReadTimeout:  2 * time.Second,
		WriteTimeout: 2 * time.Second,
	})
	defer rdb.Close()

	if err := initSchema(db, logger); err != nil {
		logger.Error("schema initialization failed", "error", err)
		os.Exit(1)
	}

	var draining atomic.Bool

	mux := http.NewServeMux()

	// Liveness: process-only check (never depends on DB/Redis to avoid restart storms).
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})

	// Readiness: verifies Postgres + Redis and fails immediately during SIGTERM drain.
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if draining.Load() {
			http.Error(w, "draining", http.StatusServiceUnavailable)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 1*time.Second)
		defer cancel()

		if err := db.PingContext(ctx); err != nil {
			logger.Warn("readiness check failed: postgres", "error", err)
			http.Error(w, "postgres unavailable", http.StatusServiceUnavailable)
			return
		}
		if err := rdb.Ping(ctx).Err(); err != nil {
			logger.Warn("readiness check failed: redis", "error", err)
			http.Error(w, "redis unavailable", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ready\n"))
	})

	mux.Handle("GET /metrics", promhttp.Handler())

	mux.HandleFunc("POST /api/jobs", func(w http.ResponseWriter, r *http.Request) {
		if maybeInjectFault(w, appVersion, injectErrorRate, injectLatencyMs, logger) {
			return
		}

		var body struct {
			Payload string `json:"payload"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil || body.Payload == "" {
			http.Error(w, `{"error":"invalid payload"}`, http.StatusBadRequest)
			return
		}

		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()

		var job Job
		err := db.QueryRowContext(
			ctx,
			`INSERT INTO jobs (payload, status) VALUES ($1, 'queued') RETURNING id, payload, status, created_at`,
			body.Payload,
		).Scan(&job.ID, &job.Payload, &job.Status, &job.CreatedAt)
		if err != nil {
			logger.Error("failed to insert job", "error", err)
			http.Error(w, `{"error":"database error"}`, http.StatusInternalServerError)
			return
		}

		if err := rdb.LPush(ctx, "jobs:queue", strconv.FormatInt(job.ID, 10)).Err(); err != nil {
			logger.Error("failed to enqueue job to redis", "job_id", job.ID, "error", err)
			http.Error(w, `{"error":"queue error"}`, http.StatusInternalServerError)
			return
		}
		_ = rdb.Del(ctx, "jobs:latest").Err()
		jobsEnqueuedTotal.Inc()

		writeJSON(w, http.StatusCreated, appVersion, map[string]any{
			"version": appVersion,
			"job":     job,
		})
	})

	mux.HandleFunc("GET /api/jobs", func(w http.ResponseWriter, r *http.Request) {
		if maybeInjectFault(w, appVersion, injectErrorRate, injectLatencyMs, logger) {
			return
		}

		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()

		if cached, err := rdb.Get(ctx, "jobs:latest").Result(); err == nil {
			redisCacheHits.Inc()
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-App-Version", appVersion)
			w.Header().Set("X-Cache", "HIT")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(cached))
			return
		}
		redisCacheMisses.Inc()

		rows, err := db.QueryContext(ctx, `SELECT id, payload, status, created_at FROM jobs ORDER BY id DESC LIMIT 20`)
		if err != nil {
			logger.Error("failed to query jobs", "error", err)
			http.Error(w, `{"error":"database error"}`, http.StatusInternalServerError)
			return
		}
		defer rows.Close()

		jobs := make([]Job, 0, 20)
		for rows.Next() {
			var j Job
			if err := rows.Scan(&j.ID, &j.Payload, &j.Status, &j.CreatedAt); err != nil {
				logger.Error("failed to scan job", "error", err)
				http.Error(w, `{"error":"database error"}`, http.StatusInternalServerError)
				return
			}
			jobs = append(jobs, j)
		}

		resp, _ := json.Marshal(map[string]any{
			"version": appVersion,
			"jobs":    jobs,
		})
		_ = rdb.Set(ctx, "jobs:latest", resp, 15*time.Second).Err()

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-App-Version", appVersion)
		w.Header().Set("X-Cache", "MISS")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(resp)
	})

	handler := instrumentMiddleware(mux, logger)

	srv := &http.Server{
		Addr:              ":" + port,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	go func() {
		logger.Info("api server starting", "port", port, "version", appVersion)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("api server crashed", "error", err)
			os.Exit(1)
		}
	}()

	<-ctx.Done()
	logger.Info("received shutdown signal, draining connections")
	draining.Store(true)
	// Allow Kubernetes endpoint propagation (ingress-nginx / kube-proxy) before closing listener.
	time.Sleep(5 * time.Second)

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.Error("graceful shutdown failed", "error", err)
	}
	logger.Info("api server stopped cleanly")
}

func initSchema(db *sql.DB, logger *slog.Logger) error {
	const ddl = `
	CREATE TABLE IF NOT EXISTS jobs (
		id BIGSERIAL PRIMARY KEY,
		payload TEXT NOT NULL,
		status TEXT NOT NULL DEFAULT 'queued',
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		processed_at TIMESTAMPTZ
	);`
	for i := 0; i < 10; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, err := db.ExecContext(ctx, ddl)
		cancel()
		if err == nil {
			return nil
		}
		logger.Warn("waiting for postgres to initialize schema", "attempt", i+1, "error", err)
		time.Sleep(2 * time.Second)
	}
	return fmt.Errorf("postgres not reachable after retries")
}

func maybeInjectFault(w http.ResponseWriter, version string, errorRate float64, latencyMs int, logger *slog.Logger) bool {
	if latencyMs > 0 {
		time.Sleep(time.Duration(latencyMs) * time.Millisecond)
	}
	if errorRate > 0 && rand.Float64() < errorRate {
		logger.Warn("injecting artificial 500 error", "version", version, "rate", errorRate)
		w.Header().Set("X-App-Version", version)
		http.Error(w, `{"error":"injected fault"}`, http.StatusInternalServerError)
		return true
	}
	return false
}

func instrumentMiddleware(next http.Handler, logger *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		dur := time.Since(start).Seconds()

		path := r.URL.Path
		if path != "/metrics" && path != "/healthz" && path != "/readyz" {
			httpRequestsTotal.WithLabelValues(r.Method, path, strconv.Itoa(rec.status)).Inc()
			httpRequestDuration.WithLabelValues(r.Method, path).Observe(dur)
			logger.Info("http_request", "method", r.Method, "path", path, "status", rec.status, "duration_ms", dur*1000)
		}
	})
}

func writeJSON(w http.ResponseWriter, code int, version string, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-App-Version", version)
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(payload)
}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func getEnvInt(key string, fallback int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return fallback
}

func getEnvFloat(key string, fallback float64) float64 {
	if v := os.Getenv(key); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			return f
		}
	}
	return fallback
}
