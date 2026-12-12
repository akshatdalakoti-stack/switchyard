package events

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Message is one record to publish.
type Message struct {
	Key     []byte
	Value   []byte
	Headers map[string]string
}

// Publisher writes messages to the event stream. Publish must be
// all-or-error: on a nil error every message was durably accepted (Kafka
// acks=all). KafkaPublisher implements it; tests use a fake.
type Publisher interface {
	Publish(ctx context.Context, msgs []Message) error
}

// PermanentError marks a publish failure that retrying cannot fix (for
// example a message larger than the broker accepts).
type PermanentError struct{ Err error }

func (e *PermanentError) Error() string { return "permanent: " + e.Err.Error() }
func (e *PermanentError) Unwrap() error { return e.Err }

// relayLockID is the advisory lock that elects a single active relay across
// all API instances. One publisher means events leave the outbox in seq
// order; two would race and could reorder events for the same payment.
const relayLockID int64 = 0x6f757462 // "outb"

// RelayConfig tunes the relay.
type RelayConfig struct {
	BatchSize    int
	PollInterval time.Duration // when the outbox is empty
	MinBackoff   time.Duration // after a failed publish
	MaxBackoff   time.Duration
	// DeadAfter is how many attempts a permanently rejected event gets
	// before it is dead-lettered so it stops blocking the queue.
	DeadAfter int
	// OnPublished and OnPublishError, if set, report each batch (for
	// metrics). They must be fast and must not block.
	OnPublished    func(events int)
	OnPublishError func(deadLettered bool)
}

// DefaultRelayConfig is suitable for production.
func DefaultRelayConfig() RelayConfig {
	return RelayConfig{BatchSize: 100, PollInterval: 500 * time.Millisecond,
		MinBackoff: 200 * time.Millisecond, MaxBackoff: 30 * time.Second, DeadAfter: 5}
}

// Relay moves committed outbox rows to the Publisher.
type Relay struct {
	db  *pgxpool.Pool
	pub Publisher
	cfg RelayConfig
	log *slog.Logger
}

// NewRelay returns a relay.
func NewRelay(db *pgxpool.Pool, pub Publisher, cfg RelayConfig, log *slog.Logger) *Relay {
	return &Relay{db: db, pub: pub, cfg: cfg, log: log}
}

// Run publishes until ctx is cancelled. Instances that do not hold the
// leader lock wait in standby and take over if the leader goes away (its
// session ends, releasing the lock).
func (r *Relay) Run(ctx context.Context) {
	for ctx.Err() == nil {
		if err := r.lead(ctx); err != nil && ctx.Err() == nil {
			r.log.Warn("outbox relay: leadership lost or unavailable", slog.Any("error", err))
		}
		sleep(ctx, 2*time.Second)
	}
}

// lead holds the leader lock on a dedicated connection and publishes while
// it holds it.
func (r *Relay) lead(ctx context.Context) error {
	conn, err := r.db.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()

	var leader bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, relayLockID).Scan(&leader); err != nil {
		return err
	}
	if !leader {
		return nil // another instance is the leader; stay in standby
	}
	defer func() {
		_, _ = conn.Exec(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock($1)`, relayLockID)
	}()
	r.log.Info("outbox relay: elected leader")

	backoff := r.cfg.MinBackoff
	for ctx.Err() == nil {
		// Keep the lock's session alive and detect a lost connection.
		if err := conn.Ping(ctx); err != nil {
			return fmt.Errorf("leader connection lost: %w", err)
		}
		n, err := r.PublishOnce(ctx)
		switch {
		case err != nil && ctx.Err() == nil:
			r.log.Warn("outbox relay: publish failed; backing off", slog.Duration("backoff", backoff), slog.Any("error", err))
			sleep(ctx, backoff)
			backoff = min(backoff*2, r.cfg.MaxBackoff)
		case n == 0:
			backoff = r.cfg.MinBackoff
			sleep(ctx, r.cfg.PollInterval)
		default:
			backoff = r.cfg.MinBackoff // drained a batch; loop immediately
		}
	}
	return nil
}

type pending struct {
	seq      int64
	id       uuid.UUID
	key      uuid.UUID
	typ      string
	payload  []byte
	attempts int
}

// PublishOnce publishes the next batch of pending events in seq order and
// marks them published. It returns how many were published.
//
// It is all-or-nothing per batch: on a publish error nothing is marked, the
// error is recorded on the batch's rows, and the same batch is retried
// later. Events are never skipped past a failure, so ordering is preserved
// (republishing a batch whose earlier attempt partially succeeded can
// duplicate events, which consumers tolerate by de-duplicating on event ID).
func (r *Relay) PublishOnce(ctx context.Context) (int, error) {
	rows, err := r.db.Query(ctx, `
		SELECT seq, id, aggregate_id, event_type, payload, attempts
		FROM outbox_events
		WHERE published_at IS NULL AND dead_at IS NULL
		ORDER BY seq
		LIMIT $1`, r.cfg.BatchSize)
	if err != nil {
		return 0, err
	}
	var batch []pending
	for rows.Next() {
		var p pending
		if err := rows.Scan(&p.seq, &p.id, &p.key, &p.typ, &p.payload, &p.attempts); err != nil {
			rows.Close()
			return 0, err
		}
		batch = append(batch, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(batch) == 0 {
		return 0, err
	}

	msgs := make([]Message, len(batch))
	ids := make([]uuid.UUID, len(batch))
	for i, p := range batch {
		msgs[i] = Message{
			Key:   []byte(p.key.String()),
			Value: p.payload,
			Headers: map[string]string{
				"event_id":   p.id.String(),
				"event_type": p.typ,
			},
		}
		ids[i] = p.id
	}

	if perr := r.pub.Publish(ctx, msgs); perr != nil {
		if _, err := r.db.Exec(context.WithoutCancel(ctx), `
			UPDATE outbox_events SET attempts = attempts + 1, last_error = $2
			WHERE id = ANY($1)`, ids, truncate(perr.Error(), 500)); err != nil {
			r.log.Error("outbox relay: could not record publish failure", slog.Any("error", err))
		}
		// A permanent rejection of the head of the queue would block every
		// later event forever. After DeadAfter attempts, dead-letter just
		// that one event and keep going.
		var perm *PermanentError
		dead := false
		if errors.As(perr, &perm) && batch[0].attempts+1 >= r.cfg.DeadAfter {
			if _, err := r.db.Exec(context.WithoutCancel(ctx),
				`UPDATE outbox_events SET dead_at = now() WHERE id = $1`, batch[0].id); err == nil {
				dead = true
				r.log.Error("outbox relay: event dead-lettered after repeated permanent failures",
					slog.String("event_id", batch[0].id.String()), slog.String("event_type", batch[0].typ), slog.Any("error", perr))
			}
		}
		if r.cfg.OnPublishError != nil {
			r.cfg.OnPublishError(dead)
		}
		return 0, perr
	}

	if _, err := r.db.Exec(context.WithoutCancel(ctx), `
		UPDATE outbox_events SET published_at = now(), attempts = attempts + 1, last_error = NULL
		WHERE id = ANY($1)`, ids); err != nil {
		// Published but not marked: the batch will be published again.
		// At-least-once delivery; consumers de-duplicate.
		return 0, fmt.Errorf("mark published: %w", err)
	}
	if r.cfg.OnPublished != nil {
		r.cfg.OnPublished(len(batch))
	}
	return len(batch), nil
}

// Lag reports the outbox backlog: unpublished events and the age of the
// oldest. Exposed in /health so a stalled relay is visible.
func Lag(ctx context.Context, db *pgxpool.Pool) (pendingCount int64, oldest time.Duration, err error) {
	var oldestAt *time.Time
	err = db.QueryRow(ctx, `
		SELECT count(*), min(created_at) FROM outbox_events
		WHERE published_at IS NULL AND dead_at IS NULL`).Scan(&pendingCount, &oldestAt)
	if err == nil && oldestAt != nil {
		oldest = time.Since(*oldestAt)
	}
	return pendingCount, oldest, err
}

func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
