-- Sharing / fan-out model (PostgreSQL). See sqlite/0002_sharing.sql for the
-- design notes. All *_time columns are unix milliseconds.

CREATE TABLE user_items (
    id           BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    user_id      TEXT NOT NULL,
    item_id      TEXT NOT NULL,
    created_time BIGINT NOT NULL,
    updated_time BIGINT NOT NULL,
    UNIQUE (user_id, item_id)
);
CREATE INDEX idx_user_items_item ON user_items(item_id);

CREATE TABLE shares (
    id            TEXT PRIMARY KEY,
    owner_id      TEXT NOT NULL,
    item_id       TEXT NOT NULL,
    type          INTEGER NOT NULL,
    folder_id     TEXT NOT NULL DEFAULT '',
    note_id       TEXT NOT NULL DEFAULT '',
    master_key_id TEXT NOT NULL DEFAULT '',
    is_recursive     BOOLEAN NOT NULL DEFAULT FALSE,
    password_hash TEXT NOT NULL DEFAULT '',
    expires_time  BIGINT NOT NULL DEFAULT 0,
    created_time  BIGINT NOT NULL,
    updated_time  BIGINT NOT NULL
);
CREATE INDEX idx_shares_owner  ON shares(owner_id);
CREATE INDEX idx_shares_item   ON shares(item_id);
CREATE INDEX idx_shares_folder ON shares(folder_id);
CREATE INDEX idx_shares_note   ON shares(note_id);

CREATE TABLE share_users (
    id           TEXT PRIMARY KEY,
    share_id     TEXT NOT NULL,
    user_id      TEXT NOT NULL,
    status       INTEGER NOT NULL DEFAULT 0,
    master_key   TEXT NOT NULL DEFAULT '',
    can_write    BOOLEAN NOT NULL DEFAULT TRUE,
    created_time BIGINT NOT NULL,
    updated_time BIGINT NOT NULL,
    UNIQUE (share_id, user_id)
);
CREATE INDEX idx_share_users_user ON share_users(user_id);

CREATE TABLE key_values (
    kv_key       TEXT PRIMARY KEY,
    value        TEXT NOT NULL,
    updated_time BIGINT NOT NULL
);

ALTER TABLE changes ADD COLUMN previous_share_id TEXT NOT NULL DEFAULT '';

INSERT INTO user_items (user_id, item_id, created_time, updated_time)
    SELECT user_id, id, created_time, created_time FROM items;

INSERT INTO key_values (kv_key, value, updated_time)
    SELECT 'share_sync.cursor', CAST(COALESCE(MAX(counter), 0) AS TEXT), 0 FROM changes;
