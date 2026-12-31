package outbox

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Arshad1996/go-microservices-platform/internal/platform/logging"
)

type fakeStore struct {
	mu           sync.Mutex
	due          []Event
	claimCalls   int
	claimErr     error
	published    []uuid.UUID
	failed       map[uuid.UUID]failedRecord
	lastBatch    int
	lastLease    time.Duration
	publishedSeq []string
}

type failedRecord struct {
	errMsg string
	next   time.Time
}

func newFakeStore(events ...Event) *fakeStore {
	return &fakeStore{due: events, failed: map[uuid.UUID]failedRecord{}}
}

func (s *fakeStore) Claim(_ context.Context, batchSize int, _ time.Time, lease time.Duration) ([]Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.claimCalls++
	s.lastBatch = batchSize
	s.lastLease = lease
	if s.claimErr != nil {
		return nil, s.claimErr
	}
	n := min(batchSize, len(s.due))
	claimed := make([]Event, 0, n)
	for _, ev := range s.due[:n] {
		ev.Attempts++
		claimed = append(claimed, ev)
	}
	s.due = s.due[n:]
	return claimed, nil
}

func (s *fakeStore) MarkPublished(_ context.Context, id uuid.UUID, _ time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.published = append(s.published, id)
	return nil
}

func (s *fakeStore) MarkFailed(_ context.Context, id uuid.UUID, errMsg string, next time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failed[id] = failedRecord{errMsg: errMsg, next: next}
	return nil
}

type fakePublisher struct {
	mu        sync.Mutex
	failIDs   map[string]error
	delivered []Event
	seq       *[]string
}

func (p *fakePublisher) Publish(_ context.Context, ev Event) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err, ok := p.failIDs[ev.ID.String()]; ok {
		return err
	}
	p.delivered = append(p.delivered, ev)
	if p.seq != nil {
		*p.seq = append(*p.seq, ev.ID.String())
	}
	return nil
}

func testRelay(store Store, pub Publisher, opts RelayOptions) *Relay {
	r := NewRelay(store, pub, opts, logging.NewForTest())
	fixed := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	r.now = func() time.Time { return fixed }
	r.jitter = func(d time.Duration) time.Duration { return d }
	return r
}

func mkEvent(n int, typ string) Event {
	return Event{
		ID:            uuid.New(),
		AggregateType: "order",
		AggregateID:   uuid.New(),
		EventType:     typ,
		RoutingKey:    typ,
		Payload:       []byte(`{"n":1}`),
		Headers:       map[string]string{"traceparent": "00-abc-def-01"},
		CreatedAt:     time.Now(),
	}
}

func TestProcessOncePublishesAndMarks(t *testing.T) {
	e1, e2 := mkEvent(1, "order.created"), mkEvent(2, "order.created")
	store := newFakeStore(e1, e2)
	pub := &fakePublisher{failIDs: map[string]error{}}
	r := testRelay(store, pub, RelayOptions{BatchSize: 10, PollInterval: time.Second, Lease: 30 * time.Second, BaseBackoff: time.Second, MaxBackoff: time.Minute})

	processed, err := r.ProcessOnce(context.Background())
	if err != nil || processed != 2 {
		t.Fatalf("ProcessOnce() = (%d, %v), want (2, nil)", processed, err)
	}
	if len(store.published) != 2 || len(pub.delivered) != 2 {
		t.Fatalf("published=%d delivered=%d, want 2 each", len(store.published), len(pub.delivered))
	}
	if store.lastBatch != 10 || store.lastLease != 30*time.Second {
		t.Errorf("Claim args: batch=%d lease=%v", store.lastBatch, store.lastLease)
	}
	// Headers (trace context) are forwarded to the transport unchanged.
	if got := pub.delivered[0].Headers["traceparent"]; got != "00-abc-def-01" {
		t.Errorf("traceparent = %q, want forwarded", got)
	}
	if pub.delivered[0].Attempts != 1 {
		t.Errorf("attempts = %d, want 1", pub.delivered[0].Attempts)
	}
}

func TestProcessOnceFailureSchedulesRetryAndContinues(t *testing.T) {
	e1, e2, e3 := mkEvent(1, "order.created"), mkEvent(2, "order.created"), mkEvent(3, "order.created")
	store := newFakeStore(e1, e2, e3)
	pub := &fakePublisher{failIDs: map[string]error{e2.ID.String(): errors.New("broker unavailable")}}
	r := testRelay(store, pub, RelayOptions{BatchSize: 10, BaseBackoff: 2 * time.Second, MaxBackoff: time.Minute, MaxAttempts: 3})

	processed, err := r.ProcessOnce(context.Background())
	if err != nil || processed != 3 {
		t.Fatalf("ProcessOnce() = (%d, %v), want (3, nil)", processed, err)
	}
	if len(store.published) != 2 {
		t.Fatalf("published = %d, want 2", len(store.published))
	}
	rec, ok := store.failed[e2.ID]
	if !ok {
		t.Fatal("failed event was not recorded")
	}
	if !strings.Contains(rec.errMsg, "broker unavailable") {
		t.Errorf("errMsg = %q", rec.errMsg)
	}
	// First failure: next attempt = now + base backoff (jitter disabled in test).
	wantNext := r.now().Add(2 * time.Second)
	if !rec.next.Equal(wantNext) {
		t.Errorf("next attempt = %v, want %v", rec.next, wantNext)
	}
}

func TestBackoffScheduleIsCapped(t *testing.T) {
	r := testRelay(newFakeStore(), &fakePublisher{}, RelayOptions{BaseBackoff: 2 * time.Second, MaxBackoff: 10 * time.Second})
	cases := []struct {
		attempt int
		want    time.Duration
	}{
		{0, 2 * time.Second},
		{1, 2 * time.Second},
		{2, 4 * time.Second},
		{3, 8 * time.Second},
		{4, 10 * time.Second},
		{10, 10 * time.Second},
		{100, 10 * time.Second},
	}
	for _, tc := range cases {
		if got := r.backoff(tc.attempt); got != tc.want {
			t.Errorf("backoff(%d) = %v, want %v", tc.attempt, got, tc.want)
		}
	}
}

func TestProcessOnceClaimError(t *testing.T) {
	store := newFakeStore()
	store.claimErr = errors.New("database down")
	r := testRelay(store, &fakePublisher{}, RelayOptions{})
	processed, err := r.ProcessOnce(context.Background())
	if processed != 0 || err == nil || !strings.Contains(err.Error(), "database down") {
		t.Errorf("ProcessOnce() = (%d, %v), want (0, database down)", processed, err)
	}
}

func TestProcessOnceEmpty(t *testing.T) {
	r := testRelay(newFakeStore(), &fakePublisher{failIDs: map[string]error{}}, RelayOptions{})
	processed, err := r.ProcessOnce(context.Background())
	if processed != 0 || err != nil {
		t.Errorf("ProcessOnce() = (%d, %v), want (0, nil)", processed, err)
	}
}

func TestRunStopsOnContextCancel(t *testing.T) {
	store := newFakeStore()
	pub := &fakePublisher{failIDs: map[string]error{}}
	r := testRelay(store, pub, RelayOptions{PollInterval: 5 * time.Millisecond})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()

	// Give the loop a few iterations, then stop it.
	deadline := time.After(time.Second)
	for {
		store.mu.Lock()
		calls := store.claimCalls
		store.mu.Unlock()
		if calls >= 3 {
			break
		}
		select {
		case <-deadline:
			t.Fatal("relay did not poll")
		default:
			time.Sleep(2 * time.Millisecond)
		}
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Run() error = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Run() did not stop after context cancellation")
	}
}
