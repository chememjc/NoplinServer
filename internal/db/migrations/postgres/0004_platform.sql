-- Phase 11 admin platform (PostgreSQL). See sqlite/0004_platform.sql for the
-- design notes. All *_time columns are unix milliseconds.

CREATE TABLE settings (
    skey         TEXT PRIMARY KEY,
    svalue       TEXT NOT NULL,
    updated_time BIGINT NOT NULL
);

CREATE TABLE audit_log (
    id            BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    actor_user_id TEXT NOT NULL DEFAULT '',
    actor_email   TEXT NOT NULL DEFAULT '',
    action        TEXT NOT NULL,
    target        TEXT NOT NULL DEFAULT '',
    detail        TEXT NOT NULL DEFAULT '',
    ip            TEXT NOT NULL DEFAULT '',
    created_time  BIGINT NOT NULL
);
CREATE INDEX idx_audit_created ON audit_log(created_time);
CREATE INDEX idx_audit_actor ON audit_log(actor_user_id);
CREATE INDEX idx_audit_action ON audit_log(action);

ALTER TABLE users ADD COLUMN max_total_size BIGINT NOT NULL DEFAULT 0;
ALTER TABLE users ADD COLUMN total_size BIGINT NOT NULL DEFAULT 0;

UPDATE users SET total_size = COALESCE(
    (SELECT SUM(content_size) FROM items WHERE items.user_id = users.id), 0);
