package outbox

import (
	"context"
	"log/slog"
	"math"
	"math/rand/v2"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/Arshad1996/go-microservices-platform/internal/platform/observability"
)

// RelayOptions tunes the relay loop.
type RelayOptions struct {
	PollInterval time.Duration
	BatchSize    int
	MaxAttempts  int
	BaseBackoff  time.Duration
	MaxBackoff   time.Duration
	Lease        time.Duration
}

// Relay publishes claimed outbox events. It is safe to run several instances
// concurrently because Claim skips rows locked by other relays.
type Relay struct {
	store     Store
	publisher Publisher
	logger    *slog.Logger
	opts      RelayOptions
	now       func() time.Time
	jitter    func(time.Duration) time.Duration
	tracer    trace.Tracer
}

// NewRelay builds a relay.
func NewRelay(store Store, publisher Publisher, opts RelayOptions, logger *slog.Logger) *Relay {
	if logger == nil {
		logger = slog.Default()
	}
	if opts.BatchSize < 1 {
		opts.BatchSize = 50
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = time.Second
	}
	if opts.MaxAttempts < 1 {
		opts.MaxAttempts = 10
	}
	if opts.BaseBackoff <= 0 {
		opts.BaseBackoff = 2 * time.Second
	}
	if opts.MaxBackoff < opts.BaseBackoff {
		opts.MaxBackoff = opts.BaseBackoff
	}
	if opts.Lease <= 0 {
		opts.Lease = 30 * time.Second
	}
	return &Relay{
		store:     store,
		publisher: publisher,
		logger:    logger,
		opts:      opts,
		now:       func() time.Time { return time.Now().UTC() },
		// Full jitter between 50% and 100% of the computed backoff.
		jitter: func(d time.Duration) time.Duration {
			if d <= 0 {
				return 0
			}
			return time.Duration(float64(d) * (0.5 + 0.5*rand.Float64()))
		},
		tracer: otel.Tracer("go-microservices-platform/outbox"),
	}
}

// Run polls until ctx is cancelled. It processes a full batch immediately,
// otherwise waits PollInterval between polls.
func (r *Relay) Run(ctx context.Context) error {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
			processed, err := r.ProcessOnce(ctx)
			if err != nil && ctx.Err() == nil {
				r.logger.Error("outbox relay iteration failed", "error", err.Error())
			}
			if processed >= r.opts.BatchSize && ctx.Err() == nil {
				timer.Reset(0)
				continue
			}
			timer.Reset(r.opts.PollInterval)
		}
	}
}

// ProcessOnce claims and publishes one batch. It returns the number of claimed
// events. Failures of individual publications are recorded on the row and do
// not stop the rest of the batch.
func (r *Relay) ProcessOnce(ctx context.Context) (int, error) {
	now := r.now()
	events, err := r.store.Claim(ctx, r.opts.BatchSize, now, r.opts.Lease)
	if err != nil {
		return 0, err
	}
	for _, ev := range events {
		r.publishOne(ctx, ev)
	}
	return len(events), nil
}

func (r *Relay) publishOne(ctx context.Context, ev Event) {
	evCtx := observability.ExtractContext(ctx, ev.Headers)
	evCtx, span := r.tracer.Start(evCtx, "outbox.publish",
		trace.WithSpanKind(trace.SpanKindProducer),
		trace.WithAttributes(
			attribute.String("messaging.message.id", ev.ID.String()),
			attribute.String("messaging.destination.name", ev.RoutingKey),
			attribute.String("event.type", ev.EventType),
			attribute.Int("outbox.attempt", ev.Attempts),
		))
	defer span.End()

	pubCtx, cancel := context.WithTimeout(evCtx, 15*time.Second)
	err := r.publisher.Publish(pubCtx, ev)
	cancel()

	if err != nil {
		backoff := r.jitter(r.backoff(ev.Attempts))
		next := r.now().Add(backoff)
		if markErr := r.store.MarkFailed(ctx, ev.ID, err.Error(), next); markErr != nil {
			r.logger.Error("failed to record outbox failure", "event_id", ev.ID.String(), "error", markErr.Error())
		}
		level := slog.LevelWarn
		if ev.Attempts >= r.opts.MaxAttempts {
			// Never drop events: after MaxAttempts the backoff is capped and the
			// event keeps being retried while logging at error level.
			level = slog.LevelError
		}
		r.logger.Log(ctx, level, "outbox event publication failed",
			"event_id", ev.ID.String(),
			"event_type", ev.EventType,
			"attempt", ev.Attempts,
			"next_attempt_in_ms", backoff.Milliseconds(),
			"error", err.Error(),
		)
		span.RecordError(err)
		return
	}

	if markErr := r.store.MarkPublished(ctx, ev.ID, r.now()); markErr != nil {
		// The event was published but not marked; it will be retried after the
		// lease expires. At-least-once semantics; consumers deduplicate by ID.
		r.logger.Error("outbox event published but not marked; it will be re-published",
			"event_id", ev.ID.String(), "error", markErr.Error())
	}
}

// backoff returns base * 2^(attempt-1), capped at MaxBackoff.
func (r *Relay) backoff(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	mult := math.Pow(2, float64(attempt-1))
	d := time.Duration(float64(r.opts.BaseBackoff) * mult)
	if d > r.opts.MaxBackoff || d <= 0 {
		return r.opts.MaxBackoff
	}
	return d
}
