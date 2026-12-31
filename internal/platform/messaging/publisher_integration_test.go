//go:build integration

package messaging

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"

	"github.com/Arshad1996/go-microservices-platform/internal/platform/logging"
)

// setupRabbit connects to TEST_RABBITMQ_URL and declares a throwaway exchange
// and queue for the test. Without TEST_RABBITMQ_URL the test is skipped.
func setupRabbit(t *testing.T) (url, exchange, queue string, ch *amqp.Channel) {
	t.Helper()
	url = os.Getenv("TEST_RABBITMQ_URL")
	if url == "" {
		t.Skip("TEST_RABBITMQ_URL is not set; skipping RabbitMQ integration test")
	}
	conn, err := amqp.Dial(url)
	if err != nil {
		t.Fatalf("dial RabbitMQ: %v", err)
	}
	ch, err = conn.Channel()
	if err != nil {
		_ = conn.Close()
		t.Fatalf("open channel: %v", err)
	}
	suffix := uuid.NewString()[:8]
	exchange = "it.events." + suffix
	queue = "it.queue." + suffix

	if err := ch.ExchangeDeclare(exchange, "topic", false, false, false, false, nil); err != nil {
		t.Fatalf("declare exchange: %v", err)
	}
	if _, err := ch.QueueDeclare(queue, false, false, false, false, nil); err != nil {
		t.Fatalf("declare queue: %v", err)
	}
	if err := ch.QueueBind(queue, "order.created", exchange, false, nil); err != nil {
		t.Fatalf("bind queue: %v", err)
	}
	t.Cleanup(func() {
		_, _ = ch.QueueDelete(queue, false, false, false)
		_ = ch.ExchangeDelete(exchange, false, false)
		_ = ch.Close()
		_ = conn.Close()
	})
	return url, exchange, queue, ch
}

func TestPublisherDeliversToBoundQueueWithConfirm(t *testing.T) {
	url, exchange, queue, ch := setupRabbit(t)
	pub := NewPublisher(url, exchange, logging.NewForTest())
	defer pub.Close()

	ev := Event{
		ID:            uuid.NewString(),
		Type:          "order.created",
		RoutingKey:    "order.created",
		Payload:       []byte(`{"order_id":"abc","total_minor":4498}`),
		Headers:       map[string]string{"traceparent": "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"},
		OccurredAt:    time.Now().UTC().Truncate(time.Second),
		SchemaVersion: "1",
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := pub.Publish(ctx, ev); err != nil {
		t.Fatalf("Publish: %v", err)
	}

	var msg amqp.Delivery
	deadline := time.Now().Add(10 * time.Second)
	for {
		m, ok, err := ch.Get(queue, true)
		if err != nil {
			t.Fatalf("get message: %v", err)
		}
		if ok {
			msg = m
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("published event did not arrive in the bound queue")
		}
		time.Sleep(50 * time.Millisecond)
	}

	if msg.MessageId != ev.ID {
		t.Errorf("MessageId = %q, want %q", msg.MessageId, ev.ID)
	}
	if msg.Type != "order.created" || msg.ContentType != "application/json" {
		t.Errorf("Type=%q ContentType=%q", msg.Type, msg.ContentType)
	}
	if msg.DeliveryMode != amqp.Persistent {
		t.Errorf("DeliveryMode = %d, want persistent", msg.DeliveryMode)
	}
	if string(msg.Body) != string(ev.Payload) {
		t.Errorf("body = %s, want %s", msg.Body, ev.Payload)
	}
	if got := msg.Headers["traceparent"]; got != ev.Headers["traceparent"] {
		t.Errorf("traceparent header = %v, want %q", got, ev.Headers["traceparent"])
	}
	if got := msg.Headers["x-event-id"]; got != ev.ID {
		t.Errorf("x-event-id = %v, want %q", got, ev.ID)
	}
	if got := msg.Headers["x-event-type"]; got != "order.created" {
		t.Errorf("x-event-type = %v", got)
	}
	if got := msg.Headers["x-event-schema-version"]; got != "1" {
		t.Errorf("x-event-schema-version = %v", got)
	}
}
