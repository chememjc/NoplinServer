-- Phase 11 admin platform (MySQL/MariaDB). See sqlite/0004_platform.sql for the
-- design notes. All *_time columns are unix milliseconds. skey uses VARCHAR(191)
-- so it fits a utf8mb4 primary key under the InnoDB index-length limit.

CREATE TABLE settings (
    skey         VARCHAR(191) PRIMARY KEY,
    svalue       TEXT NOT NULL,
    updated_time BIGINT NOT NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE audit_log (
    id            BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
    actor_user_id CHAR(32) NOT NULL DEFAULT '',
    actor_email   VARCHAR(255) NOT NULL DEFAULT '',
    action        VARCHAR(64) NOT NULL,
    target        VARCHAR(255) NOT NULL DEFAULT '',
    detail        TEXT NOT NULL,
    ip            VARCHAR(64) NOT NULL DEFAULT '',
    created_time  BIGINT NOT NULL,
    KEY idx_audit_created (created_time),
    KEY idx_audit_actor (actor_user_id),
    KEY idx_audit_action (action)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

ALTER TABLE users ADD COLUMN max_total_size BIGINT NOT NULL DEFAULT 0;
ALTER TABLE users ADD COLUMN total_size BIGINT NOT NULL DEFAULT 0;

UPDATE users SET total_size = COALESCE(
    (SELECT SUM(content_size) FROM items WHERE items.user_id = users.id), 0);
