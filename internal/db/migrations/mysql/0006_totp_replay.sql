-- Record the last TOTP time-step a user successfully authenticated with, so a
-- code cannot be replayed (MySQL/MariaDB). See sqlite/0006_totp_replay.sql for
-- the design notes.
ALTER TABLE users ADD COLUMN last_totp_step BIGINT NOT NULL DEFAULT 0;
