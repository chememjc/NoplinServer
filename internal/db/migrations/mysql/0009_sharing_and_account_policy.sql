-- Sharing/publishing extensions and account password policy (MySQL/MariaDB).
-- See sqlite/0009_sharing_and_account_policy.sql for the design notes.
-- password_plain uses VARCHAR (not TEXT) so the DEFAULT is portable across
-- MySQL versions, mirroring mysql/0003's note.

ALTER TABLE users ADD COLUMN must_change_password TINYINT(1) NOT NULL DEFAULT 0;
ALTER TABLE users ADD COLUMN max_note_width INTEGER NOT NULL DEFAULT 0;

ALTER TABLE shares ADD COLUMN password_plain VARCHAR(255) NOT NULL DEFAULT '';
ALTER TABLE shares ADD COLUMN allow_recipient_publish TINYINT(1) NOT NULL DEFAULT 0;
ALTER TABLE shares ADD COLUMN allow_anonymous_edit TINYINT(1) NOT NULL DEFAULT 0;

CREATE TABLE share_edit_backups (
    share_id            CHAR(32) PRIMARY KEY,
    body                LONGBLOB NOT NULL,
    source_updated_time BIGINT NOT NULL,
    created_time        BIGINT NOT NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
