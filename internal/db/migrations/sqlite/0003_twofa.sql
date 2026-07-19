-- TOTP two-factor authentication and password-reset tokens (SQLite).
-- All *_time columns are unix milliseconds.

-- totp_secret holds the AES-GCM encrypted (base64 nonce+ciphertext) TOTP
-- secret; never the raw secret. totp_enabled is set once the user confirms a
-- code during enrollment. totp_required lets an admin force enrollment.
ALTER TABLE users ADD COLUMN totp_secret TEXT NOT NULL DEFAULT '';
ALTER TABLE users ADD COLUMN totp_enabled INTEGER NOT NULL DEFAULT 0;
ALTER TABLE users ADD COLUMN totp_required INTEGER NOT NULL DEFAULT 0;

-- One-time recovery codes, bcrypt-hashed (code_hash), consumed on use.
CREATE TABLE recovery_codes (
    id           TEXT PRIMARY KEY,
    user_id      TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    code_hash    TEXT NOT NULL,
    used         INTEGER NOT NULL DEFAULT 0,
    created_time INTEGER NOT NULL
);
CREATE INDEX idx_recovery_codes_user ON recovery_codes(user_id);

-- Password-reset tokens. token_hash is the SHA-256 (hex) of the high-entropy
-- token mailed to the user; the raw token is never stored.
CREATE TABLE password_reset_tokens (
    id           TEXT PRIMARY KEY,
    user_id      TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    token_hash   TEXT NOT NULL UNIQUE,
    used         INTEGER NOT NULL DEFAULT 0,
    expires_time INTEGER NOT NULL,
    created_time INTEGER NOT NULL
);
CREATE INDEX idx_password_reset_user ON password_reset_tokens(user_id);
