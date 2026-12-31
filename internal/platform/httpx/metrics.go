package httpx

import (
	"time"

	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// Metrics records RED metrics (rate, errors, duration) for every request using
// low-cardinality attributes only: method, route template and status code.
func Metrics() gin.HandlerFunc {
	meter := otel.Meter("go-microservices-platform/http")
	requests, _ := meter.Int64Counter("app.http.server.requests",
		metric.WithDescription("Total HTTP requests processed"))
	duration, _ := meter.Float64Histogram("app.http.server.duration",
		metric.WithDescription("HTTP request duration"), metric.WithUnit("s"))

	return func(c *gin.Context) {
		start := time.Now()
		c.Next()

		route := c.FullPath()
		if route == "" {
			route = "unmatched"
		}
		attrs := metric.WithAttributes(
			attribute.String("http.request.method", c.Request.Method),
			attribute.String("http.route", route),
			attribute.Int("http.response.status_code", c.Writer.Status()),
		)
		ctx := c.Request.Context()
		requests.Add(ctx, 1, attrs)
		duration.Record(ctx, time.Since(start).Seconds(), attrs)
	}
}
