package events_test

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/segmentio/kafka-go"

	"github.com/akshatdalakoti-stack/switchyard/internal/database"
	"github.com/akshatdalakoti-stack/switchyard/internal/events"
	"github.com/akshatdalakoti-stack/switchyard/internal/testutil/testdb"
	"github.com/akshatdalakoti-stack/switchyard/internal/testutil/testinfra"
)

func quiet() *slog.Logger { return slog.New(slog.DiscardHandler) }

// enqueue writes n events for aggregate in separate committed transactions.
func enqueue(t *testing.T, pool *pgxpool.Pool, aggregate uuid.UUID, types ...events.Type) {
	t.Helper()
	for _, typ := range types {
		err := database.WithTx(context.Background(), pool, func(tx pgx.Tx) error {
			return events.Enqueue(context.Background(), tx, typ, aggregate, events.PaymentData{PaymentID: aggregate})
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

type fakePublisher struct {
	mu   sync.Mutex
	msgs []events.Message
	fail func(batch []events.Message) error
}

func (p *fakePublisher) Publish(_ context.Context, msgs []events.Message) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.fail != nil {
		if err := p.fail(msgs); err != nil {
			return err
		}
	}
	p.msgs = append(p.msgs, msgs...)
	return nil
}

func (p *fakePublisher) types() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]string, len(p.msgs))
	for i, m := range p.msgs {
		out[i] = m.Headers["event_type"]
	}
	return out
}

func relayCfg() events.RelayConfig {
	c := events.DefaultRelayConfig()
	c.PollInterval, c.MinBackoff, c.MaxBackoff, c.DeadAfter = 10*time.Millisecond, 5*time.Millisecond, 20*time.Millisecond, 3
	return c
}

func pendingCount(t *testing.T, pool *pgxpool.Pool) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM outbox_events WHERE published_at IS NULL AND dead_at IS NULL`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// An event exists exactly when its transaction commits.
func TestEnqueueIsTransactional(t *testing.T) {
	t.Parallel()
	pool := testdb.New(t)
	ctx := context.Background()

	boom := errors.New("business rule failed")
	err := database.WithTx(ctx, pool, func(tx pgx.Tx) error {
		if err := events.Enqueue(ctx, tx, events.PaymentCreated, uuid.New(), events.PaymentData{}); err != nil {
			return err
		}
		return boom // the state change rolls back...
	})
	if !errors.Is(err, boom) {
		t.Fatal(err)
	}
	if n := pendingCount(t, pool); n != 0 {
		t.Fatalf("...so its event must not exist, found %d", n)
	}
	enqueue(t, pool, uuid.New(), events.PaymentCreated)
	if n := pendingCount(t, pool); n != 1 {
		t.Fatalf("committed event missing: %d", n)
	}
}

func TestRelayPublishesInOrderAndMarksPublished(t *testing.T) {
	t.Parallel()
	pool := testdb.New(t)
	a, b := uuid.New(), uuid.New()
	enqueue(t, pool, a, events.PaymentCreated)
	enqueue(t, pool, b, events.PaymentCreated)
	enqueue(t, pool, a, events.PaymentProcessed, events.PaymentRefunded)

	pub := &fakePublisher{}
	r := events.NewRelay(pool, pub, relayCfg(), quiet())
	n, err := r.PublishOnce(context.Background())
	if err != nil || n != 4 {
		t.Fatalf("published %d (err %v), want 4", n, err)
	}
	want := []string{"PaymentCreated", "PaymentCreated", "PaymentProcessed", "PaymentRefunded"}
	for i, typ := range pub.types() {
		if typ != want[i] {
			t.Fatalf("publish order %v, want %v", pub.types(), want)
		}
	}
	if string(pub.msgs[0].Key) != a.String() {
		t.Errorf("message key = %s, want the aggregate (payment) id", pub.msgs[0].Key)
	}
	var env events.Envelope
	if err := json.Unmarshal(pub.msgs[0].Value, &env); err != nil || env.AggregateID != a || env.Type != events.PaymentCreated {
		t.Errorf("value is not the envelope: %+v (%v)", env, err)
	}
	if n, _ := r.PublishOnce(context.Background()); n != 0 || pendingCount(t, pool) != 0 {
		t.Fatal("published events were not marked")
	}
}

// When Kafka is down nothing is marked or skipped; once it is back the same
// events go out in their original order.
func TestRelayFailureKeepsEventsAndOrder(t *testing.T) {
	t.Parallel()
	pool := testdb.New(t)
	agg := uuid.New()
	enqueue(t, pool, agg, events.PaymentCreated, events.PaymentProcessed)

	down := true
	pub := &fakePublisher{fail: func([]events.Message) error {
		if down {
			return errors.New("kafka: broker not available")
		}
		return nil
	}}
	r := events.NewRelay(pool, pub, relayCfg(), quiet())
	for range 2 {
		if _, err := r.PublishOnce(context.Background()); err == nil {
			t.Fatal("expected publish failure")
		}
	}
	var attempts int
	var lastErr string
	_ = pool.QueryRow(context.Background(), `SELECT attempts, last_error FROM outbox_events ORDER BY seq LIMIT 1`).Scan(&attempts, &lastErr)
	if attempts != 2 || lastErr == "" || pendingCount(t, pool) != 2 {
		t.Fatalf("attempts=%d last_error=%q pending=%d", attempts, lastErr, pendingCount(t, pool))
	}

	down = false
	if n, err := r.PublishOnce(context.Background()); err != nil || n != 2 {
		t.Fatalf("after recovery: %d %v", n, err)
	}
	if got := pub.types(); len(got) != 2 || got[0] != "PaymentCreated" || got[1] != "PaymentProcessed" {
		t.Fatalf("order after recovery: %v", got)
	}
}

// A permanently rejected event at the head of the queue is dead-lettered
// after DeadAfter attempts instead of blocking everything behind it.
func TestRelayDeadLettersPermanentFailures(t *testing.T) {
	t.Parallel()
	pool := testdb.New(t)
	enqueue(t, pool, uuid.New(), events.PaymentCreated)
	var poison string
	_ = pool.QueryRow(context.Background(), `SELECT id::text FROM outbox_events`).Scan(&poison)
	enqueue(t, pool, uuid.New(), events.PaymentCreated, events.PaymentProcessed)

	pub := &fakePublisher{fail: func(batch []events.Message) error {
		for _, m := range batch {
			if m.Headers["event_id"] == poison {
				return &events.PermanentError{Err: kafka.MessageSizeTooLarge}
			}
		}
		return nil
	}}
	r := events.NewRelay(pool, pub, relayCfg(), quiet())
	for range 3 {
		_, _ = r.PublishOnce(context.Background())
	}
	if n, err := r.PublishOnce(context.Background()); err != nil || n != 2 {
		t.Fatalf("after dead-lettering the head: published %d, err %v; want the 2 events behind it", n, err)
	}
	var dead int
	_ = pool.QueryRow(context.Background(), `SELECT count(*) FROM outbox_events WHERE dead_at IS NOT NULL AND id::text = $1`, poison).Scan(&dead)
	if dead != 1 {
		t.Fatal("poison event was not dead-lettered")
	}
}

// Two relays (two API instances): exactly one is elected and publishes;
// nothing is published twice.
func TestOnlyOneRelayLeads(t *testing.T) {
	t.Parallel()
	pool := testdb.New(t)
	for range 20 {
		enqueue(t, pool, uuid.New(), events.PaymentCreated)
	}
	p1, p2 := &fakePublisher{}, &fakePublisher{}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	for _, p := range []*fakePublisher{p1, p2} {
		wg.Add(1)
		go func() { defer wg.Done(); events.NewRelay(pool, p, relayCfg(), quiet()).Run(ctx) }()
	}
	deadline := time.Now().Add(10 * time.Second)
	for pendingCount(t, pool) > 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	wg.Wait()

	n1, n2 := len(p1.types()), len(p2.types())
	if n1+n2 != 20 || (n1 != 0 && n2 != 0) {
		t.Fatalf("publisher 1 sent %d, publisher 2 sent %d; want all 20 from exactly one leader", n1, n2)
	}
}

func TestEventLogHandlerIsIdempotent(t *testing.T) {
	t.Parallel()
	pool := testdb.New(t)
	var notified int
	h := &events.EventLogHandler{DB: pool, OnStored: func(events.Envelope) { notified++ }}
	env, _ := events.New(events.PaymentProcessed, uuid.New(), events.PaymentData{Amount: 5})
	d := events.Delivery{Envelope: env, Partition: 0, Offset: 42}

	for range 3 { // at-least-once: the same event delivered three times
		if err := h.Handle(context.Background(), d); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	_ = pool.QueryRow(context.Background(), `SELECT count(*) FROM event_log WHERE event_id = $1`, env.ID).Scan(&n)
	if n != 1 || notified != 1 {
		t.Fatalf("event_log rows=%d, notifications=%d; want 1 and 1", n, notified)
	}
}

// The real thing: outbox -> relay -> Kafka -> consumer group -> event_log.
// Every event arrives exactly once in event_log (even when the relay
// republishes a batch), and per-payment order is preserved.
func TestKafkaRoundTrip(t *testing.T) {
	t.Parallel()
	pool := testdb.New(t)
	brokers, topic := testinfra.Kafka(t, 3)

	var aggregates []uuid.UUID
	for range 10 {
		a := uuid.New()
		aggregates = append(aggregates, a)
		enqueue(t, pool, a, events.PaymentCreated, events.PaymentProcessed, events.PaymentRefunded)
	}

	pub := events.NewKafkaPublisher(brokers, topic)
	defer pub.Close()
	r := events.NewRelay(pool, pub, relayCfg(), quiet())
	if n, err := r.PublishOnce(context.Background()); err != nil || n != 30 {
		t.Fatalf("relay: %d %v", n, err)
	}
	// Simulate a crash after publishing but before marking: republish.
	if _, err := pool.Exec(context.Background(), `UPDATE outbox_events SET published_at = NULL`); err != nil {
		t.Fatal(err)
	}
	if n, err := r.PublishOnce(context.Background()); err != nil || n != 30 {
		t.Fatalf("republish: %d %v", n, err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	c := events.NewConsumer(events.NewKafkaSource(brokers, topic, "test-"+testinfra.RandomID()),
		&events.EventLogHandler{DB: pool}, nil, quiet())
	done := make(chan struct{})
	go func() { c.Run(ctx); close(done) }()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if consumed, _ := c.Stats(); consumed >= 60 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	cancel()
	<-done

	var rows int
	_ = pool.QueryRow(context.Background(), `SELECT count(*) FROM event_log`).Scan(&rows)
	if consumed, _ := c.Stats(); consumed != 60 || rows != 30 {
		t.Fatalf("consumed %d deliveries into %d event_log rows; want 60 deliveries de-duplicated to 30", consumed, rows)
	}
	for _, a := range aggregates {
		var order []string
		var partitions int
		r, _ := pool.Query(context.Background(), `SELECT event_type FROM event_log WHERE aggregate_id = $1 ORDER BY kafka_offset`, a)
		for r.Next() {
			var s string
			_ = r.Scan(&s)
			order = append(order, s)
		}
		r.Close()
		_ = pool.QueryRow(context.Background(), `SELECT count(DISTINCT kafka_partition) FROM event_log WHERE aggregate_id = $1`, a).Scan(&partitions)
		if len(order) != 3 || order[0] != "PaymentCreated" || order[2] != "PaymentRefunded" || partitions != 1 {
			t.Fatalf("payment %s: order %v across %d partitions; want created->processed->refunded on one partition", a, order, partitions)
		}
	}
}
