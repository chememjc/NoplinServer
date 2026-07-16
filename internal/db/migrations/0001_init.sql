-- Initial Noplin Server schema. All *_time columns are unix milliseconds.

CREATE TABLE users (
    id            TEXT PRIMARY KEY,
    email         TEXT NOT NULL UNIQUE COLLATE NOCASE,
    password_hash TEXT NOT NULL,
    full_name     TEXT NOT NULL DEFAULT '',
    is_admin      INTEGER NOT NULL DEFAULT 0,
    enabled       INTEGER NOT NULL DEFAULT 1,
    max_item_size INTEGER NOT NULL DEFAULT 0,
    created_time  INTEGER NOT NULL,
    updated_time  INTEGER NOT NULL
);

CREATE TABLE sessions (
    id           TEXT PRIMARY KEY,
    user_id      TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    kind         INTEGER NOT NULL DEFAULT 1,
    csrf_token   TEXT NOT NULL DEFAULT '',
    created_time INTEGER NOT NULL,
    updated_time INTEGER NOT NULL
);
CREATE INDEX idx_sessions_user ON sessions(user_id);
CREATE INDEX idx_sessions_created ON sessions(created_time);

-- content holds the exact bytes the client uploaded. jop_* columns are
-- extracted from the serialized props tail of Joplin items and are
-- zero-valued for raw blobs (".resource/<id>", "info.json", ...).
CREATE TABLE items (
    id                     TEXT PRIMARY KEY,
    user_id                TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    name                   TEXT NOT NULL,
    content                BLOB NOT NULL,
    content_size           INTEGER NOT NULL,
    jop_id                 TEXT NOT NULL DEFAULT '',
    jop_parent_id          TEXT NOT NULL DEFAULT '',
    jop_share_id           TEXT NOT NULL DEFAULT '',
    jop_type               INTEGER NOT NULL DEFAULT 0,
    jop_encryption_applied INTEGER NOT NULL DEFAULT 0,
    jop_updated_time       INTEGER NOT NULL DEFAULT 0,
    created_time           INTEGER NOT NULL,
    updated_time           INTEGER NOT NULL,
    UNIQUE (user_id, name)
);
CREATE INDEX idx_items_user_jop_id ON items(user_id, jop_id);
CREATE INDEX idx_items_user_jop_type ON items(user_id, jop_type);

-- counter gives total ordering for delta pagination; id is the opaque
-- cursor value handed to clients. Delete rows outlive their item row.
CREATE TABLE changes (
    counter      INTEGER PRIMARY KEY AUTOINCREMENT,
    id           TEXT NOT NULL UNIQUE,
    user_id      TEXT NOT NULL,
    item_id      TEXT NOT NULL,
    item_name    TEXT NOT NULL,
    type         INTEGER NOT NULL,
    created_time INTEGER NOT NULL
);
CREATE INDEX idx_changes_user_counter ON changes(user_id, counter);
CREATE INDEX idx_changes_item ON changes(item_id);

CREATE TABLE locks (
    user_id      TEXT NOT NULL,
    lock_type    INTEGER NOT NULL,
    client_type  INTEGER NOT NULL,
    client_id    TEXT NOT NULL,
    id           TEXT NOT NULL,
    updated_time INTEGER NOT NULL,
    PRIMARY KEY (user_id, lock_type, client_type, client_id)
);
