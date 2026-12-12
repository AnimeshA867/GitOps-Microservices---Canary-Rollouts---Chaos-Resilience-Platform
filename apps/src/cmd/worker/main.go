package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	_ "github.com/lib/pq"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/redis/go-redis/v9"
)

var (
	workerJobsProcessed = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "worker_jobs_processed_total",
		Help: "Total background jobs processed by the worker.",
	}, []string{"result"})

	workerJobDuration = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "worker_job_duration_seconds",
		Help:    "Time taken to process a single background job.",
		Buckets: []float64{0.01, 0.05, 0.1, 0.25, 0.5, 1.0, 2.5},
	})
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(logger)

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
	db.SetMaxOpenConns(5)
	db.SetMaxIdleConns(2)

	rdb := redis.NewClient(&redis.Options{
		Addr:         fmt.Sprintf("%s:%s", getEnv("REDIS_HOST", "redis"), getEnv("REDIS_PORT", "6379")),
		DialTimeout:  2 * time.Second,
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 2 * time.Second,
	})
	defer rdb.Close()

	// Lightweight health + metrics server for Kubernetes probes and Prometheus.
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.Handle("GET /metrics", promhttp.Handler())

	metricsSrv := &http.Server{
		Addr:              ":" + getEnv("METRICS_PORT", "9090"),
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	go func() {
		logger.Info("worker metrics server starting", "port", getEnv("METRICS_PORT", "9090"))
		if err := metricsSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("metrics server failed", "error", err)
		}
	}()

	logger.Info("background worker started, listening on jobs:queue")

	for {
		if ctx.Err() != nil {
			break
		}

		res, err := rdb.BRPop(ctx, 2*time.Second, "jobs:queue").Result()
		if err != nil {
			if errors.Is(err, redis.Nil) || errors.Is(err, context.Canceled) {
				continue
			}
			logger.Warn("redis brpop error, retrying", "error", err)
			time.Sleep(1 * time.Second)
			continue
		}

		if len(res) < 2 {
			continue
		}
		jobID, err := strconv.ParseInt(res[1], 10, 64)
		if err != nil {
			logger.Warn("invalid job id in queue", "raw", res[1])
			continue
		}

		processJob(db, rdb, jobID, logger)
	}

	logger.Info("worker received shutdown signal, exiting cleanly")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = metricsSrv.Shutdown(shutdownCtx)
}

func processJob(db *sql.DB, rdb *redis.Client, jobID int64, logger *slog.Logger) {
	start := time.Now()
	// Use a detached short context so an in-flight job finishes cleanly on SIGTERM.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Simulate brief work (25ms).
	time.Sleep(25 * time.Millisecond)

	_, err := db.ExecContext(ctx, `UPDATE jobs SET status = 'done', processed_at = NOW() WHERE id = $1`, jobID)
	dur := time.Since(start).Seconds()
	workerJobDuration.Observe(dur)

	if err != nil {
		workerJobsProcessed.WithLabelValues("error").Inc()
		logger.Error("failed to mark job done", "job_id", jobID, "error", err)
		return
	}

	_ = rdb.Del(ctx, "jobs:latest").Err()
	workerJobsProcessed.WithLabelValues("success").Inc()
	logger.Info("job_processed", "job_id", jobID, "duration_ms", dur*1000)
}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
