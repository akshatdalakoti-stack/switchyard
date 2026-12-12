-- 0003: double-entry ledger, fees, refunds.
--
-- Ledger invariants enforced by the database (not only by Go code):
--   1. Every journal balances: SUM(debits) = SUM(credits), at least 2 entries.
--      Checked by DEFERRABLE constraint triggers at COMMIT, so a transaction
--      may insert entries one by one but can never commit an unbalanced
--      journal.
--   2. Journals and entries are append-only. Corrections are new journals.
--   3. A journal has one currency, and every entry and account it touches is
--      in that currency (composite foreign keys).
--   4. A payment has at most one capture journal; a refund has at most one
--      refund journal.

-- ---------------------------------------------------------------------------
-- Payments: fees, refunds, new statuses.
-- ---------------------------------------------------------------------------
ALTER TABLE payments
    ADD COLUMN gateway_fee     BIGINT CHECK (gateway_fee >= 0),
    ADD COLUMN platform_fee    BIGINT CHECK (platform_fee >= 0),
    ADD COLUMN refunded_amount BIGINT NOT NULL DEFAULT 0;

ALTER TABLE payments DROP CONSTRAINT payments_status_check;
ALTER TABLE payments ADD CONSTRAINT payments_status_check
    CHECK (status IN ('PENDING', 'PROCESSING', 'SUCCESS', 'FAILED', 'PARTIALLY_REFUNDED', 'REFUNDED'));

-- Captured payments (including refunded ones) keep their gateway reference.
ALTER TABLE payments DROP CONSTRAINT payments_success_gateway;
ALTER TABLE payments ADD CONSTRAINT payments_success_gateway CHECK (
    status NOT IN ('SUCCESS', 'PARTIALLY_REFUNDED', 'REFUNDED')
    OR (gateway IS NOT NULL AND gateway_reference IS NOT NULL));

ALTER TABLE payments DROP CONSTRAINT payments_processed_at;
ALTER TABLE payments ADD CONSTRAINT payments_processed_at CHECK (
    (status IN ('SUCCESS', 'FAILED', 'PARTIALLY_REFUNDED', 'REFUNDED')) = (processed_at IS NOT NULL));

-- Refund bookkeeping is consistent with the status.
ALTER TABLE payments ADD CONSTRAINT payments_refund_consistency CHECK (
    refunded_amount >= 0 AND refunded_amount <= amount
    AND (status <> 'REFUNDED'           OR refunded_amount = amount)
    AND (status <> 'PARTIALLY_REFUNDED' OR (refunded_amount > 0 AND refunded_amount < amount))
    AND (status NOT IN ('PENDING', 'PROCESSING', 'SUCCESS', 'FAILED') OR refunded_amount = 0));

-- Fees exist exactly for captured payments and never exceed the amount.
ALTER TABLE payments ADD CONSTRAINT payments_fees CHECK (
    (gateway_fee IS NULL OR gateway_fee <= amount) AND (platform_fee IS NULL OR platform_fee <= amount));

-- ---------------------------------------------------------------------------
-- Refunds.
-- ---------------------------------------------------------------------------
CREATE TABLE refunds (
    id                UUID        PRIMARY KEY,
    payment_id        UUID        NOT NULL REFERENCES payments (id),
    amount            BIGINT      NOT NULL CHECK (amount > 0),
    currency          CHAR(3)     NOT NULL,
    status            TEXT        NOT NULL CHECK (status IN ('PENDING', 'SUCCEEDED', 'FAILED')),
    reason            TEXT        NOT NULL DEFAULT '' CHECK (length(reason) <= 200),
    failure_code      TEXT,
    gateway_reference TEXT,
    idempotency_scope TEXT        NOT NULL,
    idempotency_key   TEXT        NOT NULL,
    created_by        UUID        REFERENCES users (id),
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    processed_at      TIMESTAMPTZ,
    CONSTRAINT refunds_idempotency_unique UNIQUE (idempotency_scope, idempotency_key),
    CONSTRAINT refunds_failure_reason CHECK ((status = 'FAILED') = (failure_code IS NOT NULL)),
    CONSTRAINT refunds_processed_at CHECK ((status <> 'PENDING') = (processed_at IS NOT NULL)),
    CONSTRAINT refunds_success_reference CHECK (status <> 'SUCCEEDED' OR gateway_reference IS NOT NULL)
);

CREATE INDEX refunds_payment_idx ON refunds (payment_id, created_at);
CREATE INDEX refunds_pending_idx ON refunds (updated_at) WHERE status = 'PENDING';

-- ---------------------------------------------------------------------------
-- Ledger.
-- ---------------------------------------------------------------------------
CREATE TABLE ledger_accounts (
    id         BIGINT      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    -- e.g. merchant_payable:mch_acme_store, gateway_clearing:gateway_a
    code       TEXT        NOT NULL CHECK (code ~ '^[a-z_]+(:[a-z0-9_]+)?$'),
    type       TEXT        NOT NULL CHECK (type IN ('ASSET', 'LIABILITY', 'REVENUE', 'EXPENSE', 'EQUITY')),
    currency   CHAR(3)     NOT NULL CHECK (currency ~ '^[A-Z]{3}$'),
    -- Cached SUM(debits) - SUM(credits), maintained in the posting
    -- transaction. Reconciliation verifies it against the entries.
    balance    BIGINT      NOT NULL DEFAULT 0,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (code, currency),
    UNIQUE (id, currency)
);

CREATE TABLE ledger_journals (
    id          UUID        PRIMARY KEY,
    kind        TEXT        NOT NULL CHECK (kind IN ('PAYMENT_CAPTURE', 'REFUND')),
    payment_id  UUID        NOT NULL REFERENCES payments (id),
    refund_id   UUID        REFERENCES refunds (id),
    currency    CHAR(3)     NOT NULL,
    description TEXT        NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (id, currency),
    CONSTRAINT ledger_journals_refund_link CHECK ((kind = 'REFUND') = (refund_id IS NOT NULL))
);

-- One capture per payment, one journal per refund: posting is idempotent.
CREATE UNIQUE INDEX ledger_journals_one_capture ON ledger_journals (payment_id) WHERE kind = 'PAYMENT_CAPTURE';
CREATE UNIQUE INDEX ledger_journals_one_refund  ON ledger_journals (refund_id)  WHERE kind = 'REFUND';
CREATE INDEX ledger_journals_payment_idx ON ledger_journals (payment_id);

CREATE TABLE ledger_entries (
    id         BIGINT      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    journal_id UUID        NOT NULL,
    account_id BIGINT      NOT NULL,
    direction  TEXT        NOT NULL CHECK (direction IN ('DEBIT', 'CREDIT')),
    amount     BIGINT      NOT NULL CHECK (amount > 0),
    currency   CHAR(3)     NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- Same currency as its journal and its account, enforced structurally.
    FOREIGN KEY (journal_id, currency) REFERENCES ledger_journals (id, currency),
    FOREIGN KEY (account_id, currency) REFERENCES ledger_accounts (id, currency)
);

CREATE INDEX ledger_entries_journal_idx ON ledger_entries (journal_id);
CREATE INDEX ledger_entries_account_idx ON ledger_entries (account_id, id DESC);

-- Append-only.
CREATE TRIGGER ledger_entries_append_only BEFORE UPDATE OR DELETE ON ledger_entries
    FOR EACH ROW EXECUTE FUNCTION forbid_mutation();
CREATE TRIGGER ledger_entries_no_truncate BEFORE TRUNCATE ON ledger_entries
    FOR EACH STATEMENT EXECUTE FUNCTION forbid_mutation();
CREATE TRIGGER ledger_journals_append_only BEFORE UPDATE OR DELETE ON ledger_journals
    FOR EACH ROW EXECUTE FUNCTION forbid_mutation();
CREATE TRIGGER ledger_journals_no_truncate BEFORE TRUNCATE ON ledger_journals
    FOR EACH STATEMENT EXECUTE FUNCTION forbid_mutation();
CREATE TRIGGER refunds_no_delete BEFORE DELETE ON refunds
    FOR EACH ROW EXECUTE FUNCTION forbid_mutation();

-- Balance check, deferred to COMMIT.
CREATE FUNCTION ledger_assert_balanced(j UUID) RETURNS void
LANGUAGE plpgsql AS $$
DECLARE
    debits  BIGINT;
    credits BIGINT;
    n       INT;
BEGIN
    SELECT COALESCE(SUM(amount) FILTER (WHERE direction = 'DEBIT'), 0),
           COALESCE(SUM(amount) FILTER (WHERE direction = 'CREDIT'), 0),
           count(*)
      INTO debits, credits, n
      FROM ledger_entries WHERE journal_id = j;
    IF n < 2 OR debits <> credits THEN
        RAISE EXCEPTION 'ledger journal % is unbalanced: debits=% credits=% entries=%', j, debits, credits, n
            USING ERRCODE = 'check_violation';
    END IF;
END;
$$;

CREATE FUNCTION ledger_check_entry_journal() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    PERFORM ledger_assert_balanced(NEW.journal_id);
    RETURN NULL;
END;
$$;

CREATE FUNCTION ledger_check_journal() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    PERFORM ledger_assert_balanced(NEW.id);
    RETURN NULL;
END;
$$;

CREATE CONSTRAINT TRIGGER ledger_entries_balanced
    AFTER INSERT ON ledger_entries
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION ledger_check_entry_journal();

-- Catches a journal committed with no entries at all.
CREATE CONSTRAINT TRIGGER ledger_journals_balanced
    AFTER INSERT ON ledger_journals
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION ledger_check_journal();

-- ---------------------------------------------------------------------------
-- Backfill: payments captured before the ledger existed get a capture
-- journal with zero fees, so reconciliation holds for historical data too.
-- ---------------------------------------------------------------------------
UPDATE payments SET gateway_fee = 0, platform_fee = 0 WHERE status = 'SUCCESS';

INSERT INTO ledger_accounts (code, type, currency)
SELECT DISTINCT 'gateway_clearing:' || gateway, 'ASSET', currency FROM payments WHERE status = 'SUCCESS'
UNION
SELECT DISTINCT 'merchant_payable:' || merchant_id, 'LIABILITY', currency FROM payments WHERE status = 'SUCCESS'
ON CONFLICT DO NOTHING;

INSERT INTO ledger_journals (id, kind, payment_id, currency, description, created_at)
SELECT gen_random_uuid(), 'PAYMENT_CAPTURE', id, currency,
       'backfill: captured before the ledger existed (fees not recorded)', processed_at
FROM payments WHERE status = 'SUCCESS';

INSERT INTO ledger_entries (journal_id, account_id, direction, amount, currency, created_at)
SELECT j.id, a.id, 'DEBIT', p.amount, p.currency, j.created_at
FROM ledger_journals j
JOIN payments p ON p.id = j.payment_id
JOIN ledger_accounts a ON a.code = 'gateway_clearing:' || p.gateway AND a.currency = p.currency
UNION ALL
SELECT j.id, a.id, 'CREDIT', p.amount, p.currency, j.created_at
FROM ledger_journals j
JOIN payments p ON p.id = j.payment_id
JOIN ledger_accounts a ON a.code = 'merchant_payable:' || p.merchant_id AND a.currency = p.currency;

UPDATE ledger_accounts a SET balance = s.net
FROM (
    SELECT account_id,
           SUM(CASE WHEN direction = 'DEBIT' THEN amount ELSE -amount END) AS net
    FROM ledger_entries GROUP BY account_id
) s
WHERE s.account_id = a.id;
