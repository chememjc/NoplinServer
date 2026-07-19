-- TOTP two-factor authentication and password-reset tokens (PostgreSQL).
-- See sqlite/0003_twofa.sql for the design notes. All *_time columns are
-- unix milliseconds.

ALTER TABLE users ADD COLUMN totp_secret TEXT NOT NULL DEFAULT '';
ALTER TABLE users ADD COLUMN totp_enabled BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE users ADD COLUMN totp_required BOOLEAN NOT NULL DEFAULT FALSE;

CREATE TABLE recovery_codes (
    id           TEXT PRIMARY KEY,
    user_id      TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    code_hash    TEXT NOT NULL,
    used         BOOLEAN NOT NULL DEFAULT FALSE,
    created_time BIGINT NOT NULL
);
CREATE INDEX idx_recovery_codes_user ON recovery_codes(user_id);

CREATE TABLE password_reset_tokens (
    id           TEXT PRIMARY KEY,
    user_id      TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    token_hash   TEXT NOT NULL UNIQUE,
    used         BOOLEAN NOT NULL DEFAULT FALSE,
    expires_time BIGINT NOT NULL,
    created_time BIGINT NOT NULL
);
CREATE INDEX idx_password_reset_user ON password_reset_tokens(user_id);
