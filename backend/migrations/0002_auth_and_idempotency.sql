-- 0002: users and roles, idempotency keys, payment de-duplication.

-- ---------------------------------------------------------------------------
-- Users. Passwords are bcrypt hashes; plaintext never reaches the database.
-- ---------------------------------------------------------------------------
CREATE TABLE users (
    id            UUID        PRIMARY KEY,
    email         TEXT        NOT NULL CHECK (email = lower(email) AND email ~ '^[^@\s]+@[^@\s]+\.[^@\s]+$'),
    password_hash TEXT        NOT NULL CHECK (password_hash LIKE '$2%'),
    role          TEXT        NOT NULL CHECK (role IN ('ADMIN', 'OPERATOR', 'VIEWER')),
    active        BOOLEAN     NOT NULL DEFAULT true,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_login_at TIMESTAMPTZ
);

CREATE UNIQUE INDEX users_email_key ON users (email);

-- ---------------------------------------------------------------------------
-- Payment de-duplication: the last line of defence.
--
-- The idempotency_keys table below gives clients replayable responses and
-- concurrency control, but correctness does not depend on it: a payment row
-- carries its (scope, key) pair under a UNIQUE constraint, so two payments for
-- the same key cannot exist even if every layer above has a bug.
-- ---------------------------------------------------------------------------
ALTER TABLE payments
    ADD COLUMN idempotency_scope TEXT,
    ADD COLUMN idempotency_key   TEXT,
    ADD COLUMN created_by        UUID REFERENCES users (id),
    ADD CONSTRAINT payments_idempotency_pair CHECK ((idempotency_scope IS NULL) = (idempotency_key IS NULL)),
    ADD CONSTRAINT payments_idempotency_unique UNIQUE (idempotency_scope, idempotency_key);

-- Stuck-payment recovery scans non-terminal payments by age.
CREATE INDEX payments_in_flight_idx ON payments (updated_at)
    WHERE status IN ('PENDING', 'PROCESSING');

-- ---------------------------------------------------------------------------
-- Idempotency keys.
--
-- One row per (scope, key). scope is the authenticated principal, so two
-- clients choosing the same key never collide.
--
--   status IN_PROGRESS  a request holds the lease until locked_until.
--                       Concurrent duplicates get 409. If the holder crashes,
--                       the lease expires and the next retry takes over.
--   status COMPLETED    response_* holds the final response, replayed
--                       byte-for-byte to every retry.
--
-- request_hash is a SHA-256 fingerprint of the canonicalised request; a key
-- reused with a different request is rejected rather than silently replayed.
-- ---------------------------------------------------------------------------
CREATE TABLE idempotency_keys (
    scope            TEXT        NOT NULL,
    key              TEXT        NOT NULL CHECK (length(key) BETWEEN 1 AND 255),
    request_hash     TEXT        NOT NULL,
    request_path     TEXT        NOT NULL,
    status           TEXT        NOT NULL CHECK (status IN ('IN_PROGRESS', 'COMPLETED')),
    locked_until     TIMESTAMPTZ,
    response_status  INTEGER,
    response_body    BYTEA,
    response_headers JSONB       NOT NULL DEFAULT '{}'::jsonb,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    completed_at     TIMESTAMPTZ,
    expires_at       TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (scope, key),
    CONSTRAINT idempotency_completed_has_response CHECK (
        (status = 'COMPLETED') = (response_status IS NOT NULL AND completed_at IS NOT NULL)
    ),
    CONSTRAINT idempotency_in_progress_has_lease CHECK (
        status <> 'IN_PROGRESS' OR locked_until IS NOT NULL
    )
);

CREATE INDEX idempotency_keys_expires_idx ON idempotency_keys (expires_at);
