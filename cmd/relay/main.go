// Command relay publishes transactional-outbox events to RabbitMQ. It is the
// only process that talks to the broker for event publication, which keeps the
// API request path independent of broker availability. Run one or more relays
// concurrently: Claim uses FOR UPDATE SKIP LOCKED.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Arshad1996/go-microservices-platform/internal/outbox"
	"github.com/Arshad1996/go-microservices-platform/internal/platform/config"
	"github.com/Arshad1996/go-microservices-platform/internal/platform/database"
	"github.com/Arshad1996/go-microservices-platform/internal/platform/logging"
	"github.com/Arshad1996/go-microservices-platform/internal/platform/messaging"
	"github.com/Arshad1996/go-microservices-platform/internal/platform/observability"
)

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

	cfg, err := config.Load(config.RoleRelay)
	if err != nil {
		return err
	}
	logger := logging.New(os.Getenv("LOG_LEVEL"))
	slog.SetDefault(logger)
	logger.Info("starting outbox relay", "env", cfg.Env, "version", version, "exchange", cfg.RabbitMQ.Exchange)

	pool, err := database.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer database.Close(pool, logger)

	providers, err := observability.Setup(ctx, observability.Options{
		ServiceName:    cfg.OTel.ServiceName + "-relay",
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

	publisher := messaging.NewPublisher(cfg.RabbitMQ.URL, cfg.RabbitMQ.Exchange, logger)
	defer publisher.Close()

	relay := outbox.NewRelay(
		outbox.NewPostgresStore(pool),
		&publisherAdapter{pub: publisher},
		outbox.RelayOptions{
			PollInterval: cfg.Outbox.PollInterval,
			BatchSize:    cfg.Outbox.BatchSize,
			MaxAttempts:  cfg.Outbox.MaxAttempts,
			BaseBackoff:  cfg.Outbox.BaseBackoff,
			MaxBackoff:   cfg.Outbox.MaxBackoff,
			Lease:        cfg.Outbox.Lease,
		},
		logger,
	)

	logger.Info("outbox relay running", "poll_interval", cfg.Outbox.PollInterval.String(), "batch_size", cfg.Outbox.BatchSize)
	if err := relay.Run(ctx); err != nil {
		return err
	}
	logger.Info("outbox relay stopped")
	return nil
}

// publisherAdapter maps outbox events to transport events. The traceparent
// stored with the outbox row is forwarded unchanged so consumers continue the
// original request's trace.
type publisherAdapter struct {
	pub *messaging.Publisher
}

func (a *publisherAdapter) Publish(ctx context.Context, ev outbox.Event) error {
	return a.pub.Publish(ctx, messaging.Event{
		ID:            ev.ID.String(),
		Type:          ev.EventType,
		RoutingKey:    ev.RoutingKey,
		Payload:       ev.Payload,
		Headers:       ev.Headers,
		OccurredAt:    ev.CreatedAt,
		SchemaVersion: "1",
	})
}
