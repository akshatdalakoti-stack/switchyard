-- 0006: transactional outbox (producer side) and event log (consumer side).
--
-- Publishing to Kafka directly after a database commit is a dual write: a
-- crash between the two loses the event, and publishing before the commit
-- can announce a change that then rolls back. Instead, every event is
-- INSERTed into outbox_events in the same transaction as the state change it
-- describes. A relay publishes committed rows to Kafka and marks them
-- published. Delivery is at-least-once; consumers de-duplicate on event id.

CREATE TABLE outbox_events (
    -- seq orders publication. For one payment, events come from sequential
    -- transactions (the payment row lock serialises them), so seq order is
    -- commit order for every aggregate, which is what Kafka key ordering
    -- preserves downstream.
    seq           BIGINT      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    id            UUID        NOT NULL UNIQUE,
    event_type    TEXT        NOT NULL CHECK (event_type IN
                     ('PaymentCreated', 'PaymentProcessed', 'PaymentFailed', 'FraudDetected', 'PaymentRefunded')),
    aggregate_id  UUID        NOT NULL,
    -- The complete event envelope, exactly as it will be published.
    payload       JSONB       NOT NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    published_at  TIMESTAMPTZ,
    attempts      INTEGER     NOT NULL DEFAULT 0,
    last_error    TEXT,
    -- Set when an event is rejected permanently (e.g. too large for the
    -- broker) after repeated attempts, so it stops blocking the queue.
    dead_at       TIMESTAMPTZ
);

-- The relay's work queue: small, because published rows drop out of it.
CREATE INDEX outbox_pending_idx ON outbox_events (seq)
    WHERE published_at IS NULL AND dead_at IS NULL;
CREATE INDEX outbox_aggregate_idx ON outbox_events (aggregate_id, seq);

-- Consumer-side projection written by the event-log consumer. The primary
-- key on event_id makes redelivered events (at-least-once delivery) no-ops.
CREATE TABLE event_log (
    event_id        UUID        PRIMARY KEY,
    event_type      TEXT        NOT NULL,
    aggregate_id    UUID        NOT NULL,
    occurred_at     TIMESTAMPTZ NOT NULL,
    payload         JSONB       NOT NULL,
    kafka_partition INTEGER     NOT NULL,
    kafka_offset    BIGINT      NOT NULL,
    received_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX event_log_aggregate_idx ON event_log (aggregate_id, occurred_at);
CREATE INDEX event_log_received_idx ON event_log (received_at DESC);
