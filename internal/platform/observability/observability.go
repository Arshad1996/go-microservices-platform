// Package observability wires OpenTelemetry tracing, Prometheus metrics and
// W3C trace-context propagation. Tracing is enabled only when an OTLP endpoint
// is configured; the service runs normally without a collector.
package observability

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	otelprom "go.opentelemetry.io/otel/exporters/prometheus"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

// Options configures the telemetry providers.
type Options struct {
	ServiceName    string
	OTLPEndpoint   string // e.g. http://localhost:4318 ; empty disables tracing
	TraceSamplePct float64
}

// Providers holds the telemetry providers and exposes the Prometheus handler.
type Providers struct {
	TracerProvider *sdktrace.TracerProvider
	MeterProvider  *metric.MeterProvider
	Prometheus     http.Handler
	shutdown       []func(context.Context) error
}

// Setup installs global trace and meter providers. The caller must call
// Shutdown on graceful exit.
func Setup(ctx context.Context, opts Options, logger *slog.Logger) (*Providers, error) {
	if logger == nil {
		logger = slog.Default()
	}
	p := &Providers{}

	// Propagator is always installed so trace IDs flow through logs and outbox
	// headers even when no exporter is configured.
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	))

	// ----- metrics (Prometheus scrape endpoint) -----
	registry := prometheus.NewRegistry()
	registry.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	metricExporter, err := otelprom.New(otelprom.WithRegisterer(registry))
	if err != nil {
		return nil, fmt.Errorf("create prometheus exporter: %w", err)
	}
	mp := metric.NewMeterProvider(metric.WithReader(metricExporter))
	otel.SetMeterProvider(mp)
	p.MeterProvider = mp
	p.Prometheus = promhttp.HandlerFor(registry, promhttp.HandlerOpts{})
	p.shutdown = append(p.shutdown, mp.Shutdown)

	// ----- traces (OTLP/HTTP) -----
	endpoint := strings.TrimSpace(opts.OTLPEndpoint)
	if endpoint == "" {
		// No collector configured: keep a no-op tracer provider so the service
		// never blocks or retries export in the background.
		otel.SetTracerProvider(noop.NewTracerProvider())
		logger.Info("tracing disabled: OTEL_EXPORTER_OTLP_ENDPOINT is empty")
		return p, nil
	}

	exp, err := newTraceExporter(ctx, endpoint)
	if err != nil {
		// A bad endpoint should not prevent startup; fall back to no-op tracing.
		otel.SetTracerProvider(noop.NewTracerProvider())
		logger.Warn("tracing disabled: could not configure OTLP exporter", "error", err.Error())
		return p, nil
	}

	ratio := opts.TraceSamplePct
	if ratio < 0 {
		ratio = 0
	}
	if ratio > 1 {
		ratio = 1
	}
	res := resource.NewSchemaless(attribute.String("service.name", opts.ServiceName))
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(exp),
		sdktrace.WithResource(res),
		sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.TraceIDRatioBased(ratio))),
	)
	otel.SetTracerProvider(tp)
	p.TracerProvider = tp
	p.shutdown = append(p.shutdown, tp.Shutdown)
	logger.Info("tracing enabled", "otlp_endpoint", endpoint, "sample_ratio", ratio)
	return p, nil
}

func newTraceExporter(ctx context.Context, endpoint string) (*otlptrace.Exporter, error) {
	opts := []otlptracehttp.Option{}
	if u, err := url.Parse(endpoint); err == nil && u.Host != "" {
		opts = append(opts, otlptracehttp.WithEndpoint(u.Host))
		if u.Scheme != "https" {
			opts = append(opts, otlptracehttp.WithInsecure())
		}
	} else {
		// Treat a bare host:port as an insecure endpoint.
		opts = append(opts, otlptracehttp.WithEndpoint(endpoint), otlptracehttp.WithInsecure())
	}
	return otlptracehttp.New(ctx, opts...)
}

// Shutdown flushes and stops all providers.
func (p *Providers) Shutdown(ctx context.Context) error {
	var firstErr error
	for _, fn := range p.shutdown {
		if err := fn(ctx); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// TraceHeaders extracts W3C trace context from ctx into string headers (e.g.
// the traceparent header stored with outbox rows and published to RabbitMQ).
func TraceHeaders(ctx context.Context) map[string]string {
	carrier := propagation.MapCarrier{}
	otel.GetTextMapPropagator().Inject(ctx, carrier)
	out := make(map[string]string, len(carrier))
	for k, v := range carrier {
		out[k] = v
	}
	return out
}

// ExtractContext rehydrates a context from trace headers (relay/consumers).
func ExtractContext(ctx context.Context, headers map[string]string) context.Context {
	return otel.GetTextMapPropagator().Extract(ctx, propagation.MapCarrier(headers))
}

// TraceID returns the current trace ID, or an empty string when untraced.
func TraceID(ctx context.Context) string {
	sc := trace.SpanContextFromContext(ctx)
	if !sc.IsValid() {
		return ""
	}
	return sc.TraceID().String()
}
