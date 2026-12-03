package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GirayKrcy/notifier/internal/api"
	"github.com/GirayKrcy/notifier/internal/events"
	"github.com/GirayKrcy/notifier/internal/metrics"
	"github.com/GirayKrcy/notifier/internal/provider"
	"github.com/GirayKrcy/notifier/internal/store"
	"github.com/GirayKrcy/notifier/internal/worker"
	"github.com/GirayKrcy/notifier/migrations"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: logLevel()}))
	slog.SetDefault(log)

	sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool, err := connect(sigCtx, env("DATABASE_URL", "postgres://notifier:notifier@localhost:5432/notifier?sslmode=disable"), log)
	if err != nil {
		log.Error("database connection failed", "error", err)
		os.Exit(1)
	}
	defer pool.Close()

	if err := store.Migrate(sigCtx, pool, migrations.FS); err != nil {
		log.Error("migration failed", "error", err)
		os.Exit(1)
	}
	log.Info("migrations applied")

	st := store.New(pool)
	m := metrics.New()
	hub := events.NewHub()
	prov := provider.New(env("PROVIDER_URL", "http://localhost:8081/"), envDur("PROVIDER_TIMEOUT", 10*time.Second))

	engine, err := worker.New(worker.Config{
		RatePerSec:       float64(envInt("RATE_LIMIT_PER_SEC", 100)),
		Burst:            envInt("RATE_LIMIT_BURST", 1),
		Workers:          envInt("WORKERS_PER_CHANNEL", 20),
		BatchSize:        envInt("CLAIM_BATCH_SIZE", 50),
		Poll:             envDur("POLL_INTERVAL", 250*time.Millisecond),
		BackoffBase:      envDur("BACKOFF_BASE", 2*time.Second),
		BackoffMax:       envDur("BACKOFF_MAX", 5*time.Minute),
		LockTimeout:      envDur("LOCK_TIMEOUT", 2*time.Minute),
		BreakerThreshold: envInt("BREAKER_THRESHOLD", 10),
		BreakerCooldown:  envDur("BREAKER_COOLDOWN", 15*time.Second),
	}, st, prov, m, log)
	if err != nil {
		log.Error("invalid worker config", "error", err)
		os.Exit(1)
	}
	engine.WithPublisher(hub) // the same hub /ws subscribes to

	engCtx, engCancel := context.WithCancel(context.Background())
	engine.Start(engCtx)

	srv := &http.Server{
		Addr:              env("HTTP_ADDR", ":8080"),
		Handler:           api.NewServer(st, m, log, envInt("MAX_ATTEMPTS", 5)).WithHub(hub).Routes(),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		log.Info("http server listening", "addr", srv.Addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("http server error", "error", err)
			stop()
		}
	}()

	<-sigCtx.Done()
	log.Info("shutting down")
	shutCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutCtx)
	engCancel()
	engine.Stop(15 * time.Second)
	log.Info("bye")
}

func connect(ctx context.Context, url string, log *slog.Logger) (*pgxpool.Pool, error) {
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, err
	}
	for i := 0; i < 30; i++ { // wait for Postgres to accept connections
		if err = pool.Ping(ctx); err == nil {
			return pool, nil
		}
		log.Warn("waiting for database", "error", err)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return nil, err
}

func env(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

func envInt(k string, d int) int {
	if v, err := strconv.Atoi(os.Getenv(k)); err == nil {
		return v
	}
	return d
}

func envDur(k string, d time.Duration) time.Duration {
	if v, err := time.ParseDuration(os.Getenv(k)); err == nil {
		return v
	}
	return d
}

func logLevel() slog.Level {
	var l slog.Level
	if err := l.UnmarshalText([]byte(os.Getenv("LOG_LEVEL"))); err != nil {
		return slog.LevelInfo
	}
	return l
}
