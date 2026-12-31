package messaging

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Arshad1996/go-microservices-platform/internal/platform/logging"
)

func TestPublishValidatesEvent(t *testing.T) {
	p := NewPublisher("amqp://guest:guest@127.0.0.1:1/", "events", logging.NewForTest())
	cases := []Event{
		{},
		{ID: "1"},
		{ID: "1", Type: "order.created"},
		{ID: "1", RoutingKey: "order.created"},
	}
	for i, ev := range cases {
		if err := p.Publish(context.Background(), ev); err == nil {
			t.Errorf("case %d: Publish() succeeded without required fields", i)
		}
	}
}

func TestPublishFailsCleanlyWhenBrokerIsUnreachable(t *testing.T) {
	// Port 1 on loopback refuses connections immediately.
	p := NewPublisher("amqp://guest:guest@127.0.0.1:1/", "events", logging.NewForTest())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	err := p.Publish(ctx, Event{
		ID:         "evt-1",
		Type:       "order.created",
		RoutingKey: "order.created",
		Payload:    []byte(`{}`),
		OccurredAt: time.Now(),
	})
	if err == nil {
		t.Fatal("Publish() succeeded against an unreachable broker")
	}
	if !strings.Contains(err.Error(), "connect to RabbitMQ") {
		t.Errorf("error = %q, want a connection error", err.Error())
	}
	// A second call must also fail cleanly (lazy reconnect, no panic).
	if err := p.Publish(ctx, Event{ID: "evt-2", Type: "order.created", RoutingKey: "order.created", Payload: []byte(`{}`)}); err == nil {
		t.Error("second Publish() succeeded against an unreachable broker")
	}
	p.Close()
}

func TestSchemaVersionDefault(t *testing.T) {
	if got := schemaVersion(""); got != "1" {
		t.Errorf("schemaVersion(\"\") = %q, want 1", got)
	}
	if got := schemaVersion("2"); got != "2" {
		t.Errorf("schemaVersion(\"2\") = %q, want 2", got)
	}
}
