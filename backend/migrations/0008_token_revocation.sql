-- 0008: access tokens can be revoked before they expire.
--
-- Tokens are still signed JWTs, but every authenticated request now also
-- checks two things in PostgreSQL (one primary-key lookup):
--
--   users.token_version  Each token carries the version it was issued under.
--                        Changing a user's role or active flag, or an admin
--                        forcing a sign-out, increments it, which ends every
--                        session the user had.
--   revoked_tokens       Individual tokens ended by signing out, so one tab's
--                        sign-out does not end the user's other sessions.
--
-- Tokens issued before this migration carry no version and are rejected;
-- users sign in again once.

ALTER TABLE users
    ADD COLUMN token_version INTEGER NOT NULL DEFAULT 1 CHECK (token_version > 0);

CREATE TABLE revoked_tokens (
    -- The token's jti claim.
    jti        UUID        PRIMARY KEY,
    user_id    UUID        NOT NULL REFERENCES users (id),
    -- The token's own expiry: after it the row serves no purpose and is
    -- deleted by later sign-outs.
    expires_at TIMESTAMPTZ NOT NULL,
    revoked_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX revoked_tokens_expires_idx ON revoked_tokens (expires_at);
