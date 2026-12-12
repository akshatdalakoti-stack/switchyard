package events

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/segmentio/kafka-go"
)

func validMessage(t *testing.T, offset int64) kafka.Message {
	t.Helper()
	e, err := New(PaymentProcessed, uuid.New(), PaymentData{Amount: 100})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(e)
	return kafka.Message{Key: []byte(e.AggregateID.String()), Value: b, Offset: offset}
}

func TestDecodeValidation(t *testing.T) {
	t.Parallel()
	good := validMessage(t, 0).Value
	if _, err := Decode(good); err != nil {
		t.Fatalf("valid envelope rejected: %v", err)
	}
	var env map[string]any
	_ = json.Unmarshal(good, &env)
	mutate := func(k string, v any) []byte {
		m := map[string]any{}
		for kk, vv := range env {
			m[kk] = vv
		}
		m[k] = v
		b, _ := json.Marshal(m)
		return b
	}
	for name, b := range map[string][]byte{
		"not json":        []byte("{nope"),
		"unknown type":    mutate("type", "PaymentTeleported"),
		"future version":  mutate("version", 99),
		"missing id":      mutate("id", uuid.Nil.String()),
		"missing payload": mutate("data", nil),
	} {
		if _, err := Decode(b); !errors.Is(err, ErrMalformed) {
			t.Errorf("%s: err = %v, want ErrMalformed", name, err)
		}
	}
}

// fakeSource serves a fixed list of messages, then blocks until ctx ends.
type fakeSource struct {
	mu        sync.Mutex
	msgs      []kafka.Message
	committed []int64
}

func (s *fakeSource) Fetch(ctx context.Context) (kafka.Message, error) {
	s.mu.Lock()
	if len(s.msgs) > 0 {
		m := s.msgs[0]
		s.msgs = s.msgs[1:]
		s.mu.Unlock()
		return m, nil
	}
	s.mu.Unlock()
	<-ctx.Done()
	return kafka.Message{}, ctx.Err()
}

func (s *fakeSource) Commit(_ context.Context, m kafka.Message) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.committed = append(s.committed, m.Offset)
	return nil
}

func (s *fakeSource) Close() error { return nil }

func (s *fakeSource) Committed() []int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]int64(nil), s.committed...)
}

// flakyHandler fails the first `failures` calls, then succeeds.
type flakyHandler struct {
	mu       sync.Mutex
	failures int
	calls    int
	handled  []uuid.UUID
}

func (h *flakyHandler) Handle(_ context.Context, d Delivery) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls++
	if h.calls <= h.failures {
		return errors.New("database unavailable")
	}
	h.handled = append(h.handled, d.ID)
	return nil
}

type recordingPublisher struct {
	mu   sync.Mutex
	msgs []Message
	err  error
}

func (p *recordingPublisher) Publish(_ context.Context, msgs []Message) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return p.err
	}
	p.msgs = append(p.msgs, msgs...)
	return nil
}

func runConsumer(t *testing.T, c *Consumer, until func() bool) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { c.Run(ctx); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for !until() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
}

func quiet() *slog.Logger { return slog.New(slog.DiscardHandler) }

// A transient handler failure is retried, and the offset is committed only
// once the handler has succeeded: nothing is lost while a dependency is down.
func TestConsumerRetriesTransientFailuresBeforeCommitting(t *testing.T) {
	t.Parallel()
	src := &fakeSource{msgs: []kafka.Message{validMessage(t, 7)}}
	h := &flakyHandler{failures: 3}
	c := NewConsumer(src, h, nil, quiet())
	c.MinBackoff, c.MaxBackoff = time.Millisecond, 5*time.Millisecond

	runConsumer(t, c, func() bool { return len(src.Committed()) == 1 })

	if h.calls != 4 || len(h.handled) != 1 {
		t.Fatalf("handler calls=%d handled=%d, want 4 calls and 1 success", h.calls, len(h.handled))
	}
	if got := src.Committed(); len(got) != 1 || got[0] != 7 {
		t.Fatalf("committed %v, want [7] after success", got)
	}
}

// A poison message goes to the DLQ with its reason and is committed, so it
// cannot block the partition; the next message is still processed.
func TestConsumerDeadLettersPoisonMessages(t *testing.T) {
	t.Parallel()
	poison := kafka.Message{Key: []byte("k"), Value: []byte("not an envelope"), Offset: 1}
	src := &fakeSource{msgs: []kafka.Message{poison, validMessage(t, 2)}}
	h := &flakyHandler{}
	dlq := &recordingPublisher{}
	c := NewConsumer(src, h, dlq, quiet())

	runConsumer(t, c, func() bool { return len(src.Committed()) == 2 })

	if len(dlq.msgs) != 1 || string(dlq.msgs[0].Value) != "not an envelope" || dlq.msgs[0].Headers["dlq_reason"] == "" {
		t.Fatalf("dlq = %+v", dlq.msgs)
	}
	if len(h.handled) != 1 {
		t.Fatalf("the message after the poison one was not processed")
	}
	if _, dead := c.Stats(); dead != 1 {
		t.Fatalf("dead-lettered = %d, want 1", dead)
	}
}

func TestHubFanOutAndSlowSubscribers(t *testing.T) {
	t.Parallel()
	h := NewHub()
	fast, unsubFast := h.Subscribe(10)
	slow, unsubSlow := h.Subscribe(1)
	defer unsubFast()

	for range 3 {
		e, _ := New(PaymentCreated, uuid.New(), PaymentData{})
		h.Broadcast(e) // must never block, even though slow is full
	}
	if len(fast) != 3 || len(slow) != 1 {
		t.Fatalf("fast=%d slow=%d, want 3 and 1 (slow drops instead of blocking)", len(fast), len(slow))
	}
	unsubSlow()
	unsubSlow() // idempotent
	if _, open := <-slow; !open {
		// drained the one buffered event first
	}
	if h.Subscribers() != 1 {
		t.Fatalf("subscribers = %d, want 1 after unsubscribe", h.Subscribers())
	}
}

func TestHubCloseEndsSubscriptions(t *testing.T) {
	t.Parallel()
	h := NewHub()
	a, unsubA := h.Subscribe(4)
	_, unsubB := h.Subscribe(4)

	h.Close()
	if _, open := <-a; open {
		t.Fatal("subscription still open after Close")
	}
	unsubA() // unsubscribing after Close must not panic (double close)
	unsubB()
	h.Close() // idempotent
	h.Broadcast(Envelope{})

	late, unsubLate := h.Subscribe(4)
	defer unsubLate()
	if _, open := <-late; open {
		t.Fatal("Subscribe after Close returned an open channel")
	}
	if h.Subscribers() != 0 {
		t.Fatalf("subscribers = %d after Close, want 0", h.Subscribers())
	}
}
