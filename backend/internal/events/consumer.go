package events

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/segmentio/kafka-go"
)

// Delivery is a decoded event plus where it came from.
type Delivery struct {
	Envelope
	Partition int
	Offset    int64
}

// Handler processes one event. It must be idempotent: delivery is
// at-least-once, so the same event can arrive more than once.
type Handler interface {
	Handle(ctx context.Context, d Delivery) error
}

// Source is a stream of messages with explicit offset commits.
// KafkaSource implements it; tests use a fake.
type Source interface {
	Fetch(ctx context.Context) (kafka.Message, error)
	Commit(ctx context.Context, m kafka.Message) error
	Close() error
}

// Consumer reads a Source and hands each event to a Handler.
//
// Error handling separates two kinds of failure:
//
//   - Poison messages (not a valid envelope) can never succeed. They are
//     published to the dead-letter topic with the reason, then committed, so
//     one bad message cannot stall the partition.
//   - Handler errors (database down, ...) are transient. The message is
//     retried with exponential backoff and its offset is committed only after
//     the handler succeeds, so nothing is lost while a dependency recovers.
type Consumer struct {
	src     Source
	handler Handler
	dlq     Publisher
	log     *slog.Logger

	MinBackoff, MaxBackoff time.Duration

	consumed, deadLettered atomic.Int64
}

// NewConsumer returns a consumer. dlq may be nil, in which case poison
// messages are logged and skipped.
func NewConsumer(src Source, h Handler, dlq Publisher, log *slog.Logger) *Consumer {
	return &Consumer{src: src, handler: h, dlq: dlq, log: log, MinBackoff: 100 * time.Millisecond, MaxBackoff: 10 * time.Second}
}

// Stats reports how many events were processed and dead-lettered.
func (c *Consumer) Stats() (consumed, deadLettered int64) {
	return c.consumed.Load(), c.deadLettered.Load()
}

// Run consumes until ctx is cancelled.
func (c *Consumer) Run(ctx context.Context) {
	defer c.src.Close()
	for ctx.Err() == nil {
		m, err := c.src.Fetch(ctx)
		if err != nil {
			if ctx.Err() == nil {
				c.log.Warn("consumer: fetch failed", slog.Any("error", err))
				sleep(ctx, c.MinBackoff)
			}
			continue
		}
		if err := c.process(ctx, m); err != nil {
			return // only returns on ctx cancellation
		}
		c.commit(ctx, m)
	}
}

// process handles one message, retrying transient failures until it
// succeeds or ctx is cancelled.
func (c *Consumer) process(ctx context.Context, m kafka.Message) error {
	env, err := Decode(m.Value)
	if err != nil {
		c.deadLetter(ctx, m, err)
		return nil
	}
	d := Delivery{Envelope: env, Partition: m.Partition, Offset: m.Offset}

	backoff := c.MinBackoff
	for {
		err := c.handler.Handle(ctx, d)
		if err == nil {
			c.consumed.Add(1)
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		c.log.Warn("consumer: handler failed; retrying",
			slog.String("event_id", env.ID.String()), slog.String("event_type", string(env.Type)),
			slog.Duration("backoff", backoff), slog.Any("error", err))
		sleep(ctx, backoff)
		backoff = min(backoff*2, c.MaxBackoff)
	}
}

func (c *Consumer) deadLetter(ctx context.Context, m kafka.Message, reason error) {
	c.deadLettered.Add(1)
	c.log.Error("consumer: poison message sent to dead-letter topic",
		slog.Int("partition", m.Partition), slog.Int64("offset", m.Offset), slog.Any("reason", reason))
	if c.dlq == nil {
		return
	}
	msg := Message{Key: m.Key, Value: m.Value, Headers: map[string]string{
		"dlq_reason":           truncate(reason.Error(), 500),
		"dlq_source_partition": fmt.Sprint(m.Partition),
		"dlq_source_offset":    fmt.Sprint(m.Offset),
	}}
	backoff := c.MinBackoff
	for ctx.Err() == nil {
		if err := c.dlq.Publish(ctx, []Message{msg}); err == nil {
			return
		} else {
			c.log.Warn("consumer: dead-letter publish failed; retrying", slog.Any("error", err))
		}
		sleep(ctx, backoff)
		backoff = min(backoff*2, c.MaxBackoff)
	}
}

func (c *Consumer) commit(ctx context.Context, m kafka.Message) {
	backoff := c.MinBackoff
	for ctx.Err() == nil {
		err := c.src.Commit(ctx, m)
		if err == nil {
			return
		}
		// An uncommitted offset only means redelivery after a restart,
		// which the idempotent handler absorbs.
		c.log.Warn("consumer: commit failed; retrying", slog.Any("error", err))
		sleep(ctx, backoff)
		backoff = min(backoff*2, c.MaxBackoff)
	}
}

// KafkaSource reads a topic as part of a consumer group.
type KafkaSource struct{ r *kafka.Reader }

// NewKafkaSource joins consumer group `group` on topic.
func NewKafkaSource(brokers []string, topic, group string) *KafkaSource {
	return &KafkaSource{r: kafka.NewReader(kafka.ReaderConfig{
		Brokers:        brokers,
		Topic:          topic,
		GroupID:        group,
		MinBytes:       1,
		MaxBytes:       10 << 20,
		MaxWait:        250 * time.Millisecond,
		CommitInterval: 0, // synchronous commits: commit means processed
		StartOffset:    kafka.FirstOffset,
	})}
}

func (s *KafkaSource) Fetch(ctx context.Context) (kafka.Message, error) {
	return s.r.FetchMessage(ctx)
}
func (s *KafkaSource) Commit(ctx context.Context, m kafka.Message) error {
	return s.r.CommitMessages(ctx, m)
}
func (s *KafkaSource) Close() error { return s.r.Close() }

// EventLogHandler records every event in the event_log table. The primary
// key on event_id turns redeliveries into no-ops, which is what makes
// at-least-once delivery safe. After storing a *new* event it notifies
// OnStored (used to feed the live event stream).
type EventLogHandler struct {
	DB       *pgxpool.Pool
	OnStored func(Envelope)
}

// Handle implements Handler.
func (h *EventLogHandler) Handle(ctx context.Context, d Delivery) error {
	tag, err := h.DB.Exec(ctx, `
		INSERT INTO event_log (event_id, event_type, aggregate_id, occurred_at, payload, kafka_partition, kafka_offset)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (event_id) DO NOTHING`,
		d.ID, string(d.Type), d.AggregateID, d.OccurredAt, []byte(d.Data), d.Partition, d.Offset)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 1 && h.OnStored != nil {
		h.OnStored(d.Envelope)
	}
	return nil
}

// Hub fans events out to live subscribers (the SSE stream). A subscriber
// that cannot keep up loses events rather than slowing everyone else down:
// the live feed is best-effort; event_log and Kafka are the durable record.
type Hub struct {
	mu      sync.Mutex
	subs    map[chan Envelope]struct{}
	closed  bool
	dropped atomic.Int64
}

// NewHub returns an empty hub.
func NewHub() *Hub { return &Hub{subs: map[chan Envelope]struct{}{}} }

// Subscribe returns a channel of events and a function that unsubscribes.
// The channel is closed when the subscriber unsubscribes or the hub closes;
// after Close, Subscribe returns an already-closed channel.
func (h *Hub) Subscribe(buffer int) (<-chan Envelope, func()) {
	ch := make(chan Envelope, buffer)
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		close(ch)
		return ch, func() {}
	}
	h.subs[ch] = struct{}{}
	return ch, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		// Close may already have closed it.
		if _, ok := h.subs[ch]; ok {
			delete(h.subs, ch)
			close(ch)
		}
	}
}

// Close ends every subscription. Streams are long-lived requests that
// http.Server.Shutdown would otherwise wait on until its timeout, so the
// server closes the hub as soon as it starts shutting down.
func (h *Hub) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	h.closed = true
	for ch := range h.subs {
		delete(h.subs, ch)
		close(ch)
	}
}

// Broadcast delivers e to every subscriber without blocking.
func (h *Hub) Broadcast(e Envelope) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.subs {
		select {
		case ch <- e:
		default:
			h.dropped.Add(1)
		}
	}
}

// Dropped returns how many deliveries were skipped because a subscriber's
// buffer was full.
func (h *Hub) Dropped() int64 { return h.dropped.Load() }

// Subscribers returns the current subscriber count.
func (h *Hub) Subscribers() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.subs)
}

// ErrNoBrokers is returned when Kafka is not configured.
var ErrNoBrokers = errors.New("events: no Kafka brokers configured")
