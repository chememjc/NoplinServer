-- Sharing / fan-out model (MySQL/MariaDB). See sqlite/0002_sharing.sql for the
-- design notes. All *_time columns are unix milliseconds.

CREATE TABLE user_items (
    id           BIGINT AUTO_INCREMENT PRIMARY KEY,
    user_id      CHAR(32) NOT NULL,
    item_id      CHAR(32) NOT NULL,
    created_time BIGINT NOT NULL,
    updated_time BIGINT NOT NULL,
    UNIQUE KEY uq_user_items (user_id, item_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
CREATE INDEX idx_user_items_item ON user_items(item_id);

CREATE TABLE shares (
    id            CHAR(32) PRIMARY KEY,
    owner_id      CHAR(32) NOT NULL,
    item_id       CHAR(32) NOT NULL,
    type          INTEGER NOT NULL,
    folder_id     VARCHAR(32) NOT NULL DEFAULT '',
    note_id       VARCHAR(32) NOT NULL DEFAULT '',
    master_key_id VARCHAR(32) NOT NULL DEFAULT '',
    is_recursive     TINYINT(1) NOT NULL DEFAULT 0,
    password_hash VARCHAR(255) NOT NULL DEFAULT '',
    expires_time  BIGINT NOT NULL DEFAULT 0,
    created_time  BIGINT NOT NULL,
    updated_time  BIGINT NOT NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
CREATE INDEX idx_shares_owner  ON shares(owner_id);
CREATE INDEX idx_shares_item   ON shares(item_id);
CREATE INDEX idx_shares_folder ON shares(folder_id);
CREATE INDEX idx_shares_note   ON shares(note_id);

CREATE TABLE share_users (
    id           CHAR(32) PRIMARY KEY,
    share_id     CHAR(32) NOT NULL,
    user_id      CHAR(32) NOT NULL,
    status       INTEGER NOT NULL DEFAULT 0,
    master_key   TEXT NOT NULL,
    can_write    TINYINT(1) NOT NULL DEFAULT 1,
    created_time BIGINT NOT NULL,
    updated_time BIGINT NOT NULL,
    UNIQUE KEY uq_share_users (share_id, user_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
CREATE INDEX idx_share_users_user ON share_users(user_id);

CREATE TABLE key_values (
    kv_key       VARCHAR(191) PRIMARY KEY,
    value        TEXT NOT NULL,
    updated_time BIGINT NOT NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

ALTER TABLE changes ADD COLUMN previous_share_id VARCHAR(32) NOT NULL DEFAULT '';

INSERT INTO user_items (user_id, item_id, created_time, updated_time)
    SELECT user_id, id, created_time, created_time FROM items;

INSERT INTO key_values (kv_key, value, updated_time)
    SELECT 'share_sync.cursor', CAST(COALESCE(MAX(counter), 0) AS CHAR), 0 FROM changes;
