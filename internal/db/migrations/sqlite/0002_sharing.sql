-- Sharing / fan-out model (SQLite). A user "has" an item iff a user_items row
-- exists; sharing inserts these rows and the change log fans out one row per
-- member. All *_time columns are unix milliseconds.

CREATE TABLE user_items (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    user_id      TEXT NOT NULL,
    item_id      TEXT NOT NULL,
    created_time INTEGER NOT NULL,
    updated_time INTEGER NOT NULL,
    UNIQUE (user_id, item_id)
);
CREATE INDEX idx_user_items_item ON user_items(item_id);

CREATE TABLE shares (
    id            TEXT PRIMARY KEY,
    owner_id      TEXT NOT NULL,
    item_id       TEXT NOT NULL,
    type          INTEGER NOT NULL,          -- 1 note publish, 3 folder share
    folder_id     TEXT NOT NULL DEFAULT '',
    note_id       TEXT NOT NULL DEFAULT '',
    master_key_id TEXT NOT NULL DEFAULT '',
    is_recursive     INTEGER NOT NULL DEFAULT 0,
    password_hash TEXT NOT NULL DEFAULT '',   -- bcrypt of the link password ('' = none)
    expires_time  INTEGER NOT NULL DEFAULT 0, -- unix ms (0 = never)
    created_time  INTEGER NOT NULL,
    updated_time  INTEGER NOT NULL
);
CREATE INDEX idx_shares_owner  ON shares(owner_id);
CREATE INDEX idx_shares_item   ON shares(item_id);
CREATE INDEX idx_shares_folder ON shares(folder_id);
CREATE INDEX idx_shares_note   ON shares(note_id);

CREATE TABLE share_users (
    id           TEXT PRIMARY KEY,
    share_id     TEXT NOT NULL,
    user_id      TEXT NOT NULL,
    status       INTEGER NOT NULL DEFAULT 0,  -- 0 waiting, 1 accepted, 2 rejected
    master_key   TEXT NOT NULL DEFAULT '',
    can_write    INTEGER NOT NULL DEFAULT 1,
    created_time INTEGER NOT NULL,
    updated_time INTEGER NOT NULL,
    UNIQUE (share_id, user_id)
);
CREATE INDEX idx_share_users_user ON share_users(user_id);

CREATE TABLE key_values (
    kv_key       TEXT PRIMARY KEY,
    value        TEXT NOT NULL,
    updated_time INTEGER NOT NULL
);

ALTER TABLE changes ADD COLUMN previous_share_id TEXT NOT NULL DEFAULT '';

-- Forward data migration: every existing single-owner item becomes a
-- user_items row for its owner.
INSERT INTO user_items (user_id, item_id, created_time, updated_time)
    SELECT user_id, id, created_time, created_time FROM items;

-- Seed the reconciler cursor at the current change head so it never
-- reprocesses the pre-fan-out history.
INSERT INTO key_values (kv_key, value, updated_time)
    SELECT 'share_sync.cursor', CAST(COALESCE(MAX(counter), 0) AS TEXT), 0 FROM changes;
