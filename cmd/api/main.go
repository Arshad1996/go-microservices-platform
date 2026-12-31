// Command api runs the HTTP gateway and the identity, users and orders
// contexts in one process (modular monolith). Events are published by the
// separate relay command through the transactional outbox.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/Arshad1996/go-microservices-platform/internal/identity"
	"github.com/Arshad1996/go-microservices-platform/internal/orders"
	"github.com/Arshad1996/go-microservices-platform/internal/platform/auth"
	"github.com/Arshad1996/go-microservices-platform/internal/platform/cache"
	"github.com/Arshad1996/go-microservices-platform/internal/platform/config"
	"github.com/Arshad1996/go-microservices-platform/internal/platform/database"
	"github.com/Arshad1996/go-microservices-platform/internal/platform/httpx"
	"github.com/Arshad1996/go-microservices-platform/internal/platform/logging"
	"github.com/Arshad1996/go-microservices-platform/internal/platform/observability"
	"github.com/Arshad1996/go-microservices-platform/internal/platform/ratelimit"
	"github.com/Arshad1996/go-microservices-platform/internal/server"
	"github.com/Arshad1996/go-microservices-platform/migrations"
)

// version is overridden at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "fatal:", err)
		os.Exit(1)
	}
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg, err := config.Load(config.RoleAPI)
	if err != nil {
		return err
	}
	logger := logging.New(os.Getenv("LOG_LEVEL"))
	slog.SetDefault(logger)
	logger.Info("starting api", "env", cfg.Env, "version", version)

	// --- database ---
	if cfg.AutoMigrate {
		if err := database.Migrate(ctx, cfg.DatabaseURL, migrations.FS, logger); err != nil {
			return err
		}
	}
	pool, err := database.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer database.Close(pool, logger)

	// --- redis (cache + rate limiting). Redis outage does not prevent startup:
	// readiness reports it and cache/limiter degrade as documented. ---
	rdb := redis.NewClient(&redis.Options{
		Addr:         cfg.Redis.Addr,
		Password:     cfg.Redis.Password,
		DB:           cfg.Redis.DB,
		DialTimeout:  3 * time.Second,
		ReadTimeout:  2 * time.Second,
		WriteTimeout: 2 * time.Second,
	})
	defer func() { _ = rdb.Close() }()
	pingCtx, cancelPing := context.WithTimeout(ctx, 2*time.Second)
	if err := rdb.Ping(pingCtx).Err(); err != nil {
		logger.Warn("redis is not reachable at startup; cache and rate limiting will degrade", "error", err.Error())
	}
	cancelPing()

	// --- observability ---
	providers, err := observability.Setup(ctx, observability.Options{
		ServiceName:    cfg.OTel.ServiceName,
		OTLPEndpoint:   cfg.OTel.OTLPEndpoint,
		TraceSamplePct: cfg.OTel.TraceSamplePct,
	}, logger)
	if err != nil {
		return err
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := providers.Shutdown(shutdownCtx); err != nil {
			logger.Warn("telemetry shutdown failed", "error", err.Error())
		}
	}()

	// --- composition ---
	tokenManager := auth.NewTokenManager(cfg.Auth.JWTSecret, cfg.Auth.Issuer, cfg.Auth.Audience, cfg.Auth.AccessTTL)
	cacheClient := cache.New(rdb, cfg.Redis.CacheTTL, logger)

	identityRepo := identity.NewPostgresRepository(pool)
	identitySvc := identity.NewService(identityRepo, tokenManager, identity.ServiceOptions{
		BcryptCost: cfg.Auth.BcryptCost,
		AccessTTL:  cfg.Auth.AccessTTL,
		RefreshTTL: cfg.Auth.RefreshTTL,
	})

	ordersRepo := orders.NewPostgresRepository(pool)
	ordersSvc := orders.NewService(ordersRepo, cacheClient)

	router := server.NewRouter(server.Dependencies{
		Config:        cfg,
		Logger:        logger,
		TokenVerifier: tokenManager,
		Identity:      identity.NewHandler(identitySvc, cacheClient),
		Orders:        orders.NewHandler(ordersSvc),
		AuthLimiter:   ratelimit.New(rdb, cfg.RateLimit.AuthPerMinute, time.Minute, "ratelimit:auth:", logger),
		APILimiter:    ratelimit.New(rdb, cfg.RateLimit.APIPerMinute, time.Minute, "ratelimit:api:", logger),
		Readiness: []httpx.Check{
			{Name: "postgres", Fn: func(c context.Context) error { return database.Ping(c, pool) }},
			{Name: "redis", Fn: func(c context.Context) error { return cacheClient.Ping(c) }},
		},
		Prometheus: providers.Prometheus,
	})

	if err := server.Run(ctx, router, cfg.HTTP, logger); err != nil {
		return err
	}
	logger.Info("api stopped")
	return nil
}
