-- 0004: fraud assessments.
--
-- Every payment is scored before it reaches a gateway. The assessment is
-- stored once per payment (primary key), is append-only, and records which
-- rules fired and why, so every MEDIUM/HIGH decision can be explained later
-- even if the rules change (rules_version).

CREATE TABLE fraud_assessments (
    payment_id    UUID        PRIMARY KEY REFERENCES payments (id),
    score         INTEGER     NOT NULL CHECK (score BETWEEN 0 AND 100),
    level         TEXT        NOT NULL CHECK (level IN ('LOW', 'MEDIUM', 'HIGH')),
    decision      TEXT        NOT NULL CHECK (decision IN ('ALLOW', 'REVIEW', 'BLOCK')),
    -- [{"rule": "...", "points": 30, "reason": "..."}, ...]
    signals       JSONB       NOT NULL DEFAULT '[]'::jsonb CHECK (jsonb_typeof(signals) = 'array'),
    rules_version TEXT        NOT NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- Level and decision are derived from the score; keep them consistent.
    CONSTRAINT fraud_level_matches_score CHECK (
        (level = 'LOW'    AND score < 30) OR
        (level = 'MEDIUM' AND score BETWEEN 30 AND 69) OR
        (level = 'HIGH'   AND score >= 70)),
    CONSTRAINT fraud_decision_matches_level CHECK (
        (level = 'LOW' AND decision = 'ALLOW') OR
        (level = 'MEDIUM' AND decision = 'REVIEW') OR
        (level = 'HIGH' AND decision = 'BLOCK'))
);

-- The alert feed: flagged assessments, newest first.
CREATE INDEX fraud_alerts_idx ON fraud_assessments (created_at DESC, payment_id DESC)
    WHERE level IN ('MEDIUM', 'HIGH');

CREATE TRIGGER fraud_assessments_append_only BEFORE UPDATE OR DELETE ON fraud_assessments
    FOR EACH ROW EXECUTE FUNCTION forbid_mutation();

-- The velocity/anomaly features query filters a customer's recent payments.
-- payments_customer_created_idx (customer_id, created_at DESC, id DESC) from
-- 0001 already serves it.
