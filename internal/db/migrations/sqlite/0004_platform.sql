-- Phase 11 admin platform (SQLite): DB-backed runtime settings, an append-only
-- audit log, and per-user storage quotas. All *_time columns are unix
-- milliseconds.

-- settings holds runtime overrides for feature flags and quota defaults. A
-- present row wins over the TOML/config default; absence means "use config".
CREATE TABLE settings (
    skey         TEXT PRIMARY KEY,
    svalue       TEXT NOT NULL,
    updated_time INTEGER NOT NULL
);

-- audit_log is append-only (never updated): one row per security-relevant
-- action. id is an autoincrement cursor used for keyset pagination.
CREATE TABLE audit_log (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    actor_user_id TEXT NOT NULL DEFAULT '',
    actor_email   TEXT NOT NULL DEFAULT '',
    action        TEXT NOT NULL,
    target        TEXT NOT NULL DEFAULT '',
    detail        TEXT NOT NULL DEFAULT '',
    ip            TEXT NOT NULL DEFAULT '',
    created_time  INTEGER NOT NULL
);
CREATE INDEX idx_audit_created ON audit_log(created_time);
CREATE INDEX idx_audit_actor ON audit_log(actor_user_id);
CREATE INDEX idx_audit_action ON audit_log(action);

-- Per-user storage quota (owner-charged). max_total_size is the byte ceiling
-- (0 = unlimited); total_size is a running sum of the user's owned items'
-- content_size, maintained in the same transaction as item create/update/delete.
ALTER TABLE users ADD COLUMN max_total_size INTEGER NOT NULL DEFAULT 0;
ALTER TABLE users ADD COLUMN total_size INTEGER NOT NULL DEFAULT 0;

-- Backfill running totals from existing owned items.
UPDATE users SET total_size = COALESCE(
    (SELECT SUM(content_size) FROM items WHERE items.user_id = users.id), 0);
