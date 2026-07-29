-- Sharing/publishing extensions and account password policy (PostgreSQL).
-- See sqlite/0009_sharing_and_account_policy.sql for the design notes.

ALTER TABLE users ADD COLUMN must_change_password BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE users ADD COLUMN max_note_width INTEGER NOT NULL DEFAULT 0;

ALTER TABLE shares ADD COLUMN password_plain TEXT NOT NULL DEFAULT '';
ALTER TABLE shares ADD COLUMN allow_recipient_publish BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE shares ADD COLUMN allow_anonymous_edit BOOLEAN NOT NULL DEFAULT FALSE;

CREATE TABLE share_edit_backups (
    share_id            TEXT PRIMARY KEY,
    body                BYTEA NOT NULL,
    source_updated_time BIGINT NOT NULL,
    created_time        BIGINT NOT NULL
);
