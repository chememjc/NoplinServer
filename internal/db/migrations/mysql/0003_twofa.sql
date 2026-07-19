-- TOTP two-factor authentication and password-reset tokens (MySQL/MariaDB).
-- See sqlite/0003_twofa.sql for the design notes. All *_time columns are
-- unix milliseconds. totp_secret/code_hash use VARCHAR (not TEXT) so a DEFAULT
-- and a UNIQUE index are portable across MySQL versions.

ALTER TABLE users ADD COLUMN totp_secret VARCHAR(255) NOT NULL DEFAULT '';
ALTER TABLE users ADD COLUMN totp_enabled TINYINT(1) NOT NULL DEFAULT 0;
ALTER TABLE users ADD COLUMN totp_required TINYINT(1) NOT NULL DEFAULT 0;

CREATE TABLE recovery_codes (
    id           CHAR(32) PRIMARY KEY,
    user_id      CHAR(32) NOT NULL,
    code_hash    VARCHAR(255) NOT NULL,
    used         TINYINT(1) NOT NULL DEFAULT 0,
    created_time BIGINT NOT NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
CREATE INDEX idx_recovery_codes_user ON recovery_codes(user_id);

CREATE TABLE password_reset_tokens (
    id           CHAR(32) PRIMARY KEY,
    user_id      CHAR(32) NOT NULL,
    token_hash   VARCHAR(64) NOT NULL UNIQUE,
    used         TINYINT(1) NOT NULL DEFAULT 0,
    expires_time BIGINT NOT NULL,
    created_time BIGINT NOT NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
CREATE INDEX idx_password_reset_user ON password_reset_tokens(user_id);
