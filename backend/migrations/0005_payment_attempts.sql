-- 0005: payment attempts.
--
-- One row per gateway call. A payment can have several when the router fails
-- over (e.g. gateway_a errors, gateway_c approves). Attempts are written in
-- the same transaction as the payment's final status, and are append-only.
-- They power gateway analytics (success rate and latency per gateway) and
-- show exactly which path each payment took.

CREATE TABLE payment_attempts (
    id         BIGINT      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    payment_id UUID        NOT NULL REFERENCES payments (id),
    gateway    TEXT        NOT NULL CHECK (gateway ~ '^[a-z0-9_]+$'),
    outcome    TEXT        NOT NULL CHECK (outcome IN ('approved', 'declined', 'error', 'timeout')),
    latency_ms BIGINT      NOT NULL CHECK (latency_ms >= 0),
    error      TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX payment_attempts_payment_idx ON payment_attempts (payment_id, id);
-- Gateway analytics scan recent attempts per gateway.
CREATE INDEX payment_attempts_gateway_idx ON payment_attempts (gateway, created_at DESC);

CREATE TRIGGER payment_attempts_append_only BEFORE UPDATE OR DELETE ON payment_attempts
    FOR EACH ROW EXECUTE FUNCTION forbid_mutation();
