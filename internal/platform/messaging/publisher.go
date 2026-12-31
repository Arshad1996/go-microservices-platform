// Package messaging publishes outbox events to RabbitMQ with publisher
// confirms. Delivery is at-least-once: a crash between a successful publish and
// the outbox being marked published results in a duplicate, and consumers must
// deduplicate by event id (RabbitMQ MessageId header).
package messaging

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"

	"github.com/Arshad1996/go-microservices-platform/internal/platform/observability"
)

// Event is the transport-neutral message handed to the publisher.
type Event struct {
	ID            string
	Type          string
	RoutingKey    string
	Payload       []byte
	Headers       map[string]string
	OccurredAt    time.Time
	SchemaVersion string
}

// Publisher sends events to a topic exchange. It reconnects lazily after a
// broker failure.
type Publisher struct {
	url      string
	exchange string
	logger   *slog.Logger

	mu   sync.Mutex
	conn *amqp.Connection
	ch   *amqp.Channel
}

// NewPublisher creates a publisher. No connection is opened until Publish.
func NewPublisher(url, exchange string, logger *slog.Logger) *Publisher {
	if logger == nil {
		logger = slog.Default()
	}
	return &Publisher{url: url, exchange: exchange, logger: logger}
}

// Publish sends one event to the configured topic exchange and waits for a
// broker confirm. The routing key is the event type (e.g. "order.created").
func (p *Publisher) Publish(ctx context.Context, ev Event) error {
	if ev.ID == "" || ev.Type == "" || ev.RoutingKey == "" {
		return errors.New("event id, type and routing key are required")
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	if err := p.ensureChannel(); err != nil {
		return err
	}

	pubCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	headers := amqp.Table{
		"x-event-id":             ev.ID,
		"x-event-type":           ev.Type,
		"x-event-schema-version": schemaVersion(ev.SchemaVersion),
		"x-content-type":         "application/json",
	}
	for k, v := range ev.Headers {
		headers[k] = v
	}

	msg := amqp.Publishing{
		ContentType:  "application/json",
		DeliveryMode: amqp.Persistent,
		MessageId:    ev.ID,
		Type:         ev.Type,
		Timestamp:    ev.OccurredAt.UTC(),
		Headers:      headers,
		Body:         ev.Payload,
	}
	if err := p.ch.PublishWithContext(pubCtx, p.exchange, ev.RoutingKey, false, false, msg); err != nil {
		// Drop the channel so the next attempt reconnects.
		p.closeLocked()
		return fmt.Errorf("publish event %s: %w", ev.ID, err)
	}
	select {
	case confirm, ok := <-p.ch.NotifyPublish(make(chan amqp.Confirmation, 1)):
		if !ok || !confirm.Ack {
			p.closeLocked()
			return fmt.Errorf("publish event %s was not confirmed by the broker", ev.ID)
		}
	case <-pubCtx.Done():
		p.closeLocked()
		return fmt.Errorf("publish event %s: %w", ev.ID, pubCtx.Err())
	}
	return nil
}

func (p *Publisher) ensureChannel() error {
	if p.conn != nil && !p.conn.IsClosed() && p.ch != nil && !p.ch.IsClosed() {
		return nil
	}
	p.closeLocked()

	conn, err := amqp.DialConfig(p.url, amqp.Config{
		Dial: amqp.DefaultDial(10 * time.Second),
		Properties: amqp.Table{
			"connection_name": "go-microservices-platform-relay",
		},
	})
	if err != nil {
		return fmt.Errorf("connect to RabbitMQ: %w", err)
	}
	ch, err := conn.Channel()
	if err != nil {
		_ = conn.Close()
		return fmt.Errorf("open RabbitMQ channel: %w", err)
	}
	if err := ch.Confirm(false); err != nil {
		_ = ch.Close()
		_ = conn.Close()
		return fmt.Errorf("enable publisher confirms: %w", err)
	}
	if err := ch.ExchangeDeclare(p.exchange, "topic", true, false, false, false, nil); err != nil {
		_ = ch.Close()
		_ = conn.Close()
		return fmt.Errorf("declare exchange %q: %w", p.exchange, err)
	}
	p.conn = conn
	p.ch = ch
	p.logger.Info("connected to RabbitMQ", "exchange", p.exchange)
	return nil
}

func (p *Publisher) closeLocked() {
	if p.ch != nil {
		_ = p.ch.Close()
		p.ch = nil
	}
	if p.conn != nil {
		_ = p.conn.Close()
		p.conn = nil
	}
}

// Close releases the broker connection.
func (p *Publisher) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closeLocked()
}

// PublishWithTrace injects the trace context from ctx into event headers.
func PublishWithTrace(ctx context.Context, p *Publisher, ev Event) error {
	if ev.Headers == nil {
		ev.Headers = map[string]string{}
	}
	for k, v := range observability.TraceHeaders(ctx) {
		ev.Headers[k] = v
	}
	return p.Publish(ctx, ev)
}

func schemaVersion(v string) string {
	if v == "" {
		return "1"
	}
	return v
}
