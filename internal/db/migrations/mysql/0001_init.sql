-- Initial Noplin Server schema (MySQL/MariaDB). All *_time columns are unix
-- milliseconds. ids are the 32-hex Joplin-style ids (model.NewID); item names
-- top out at 512 bytes (Joplin path-like names such as ".resource/<id>").
--
-- InnoDB key-length check for the items(user_id, name) unique key:
-- utf8mb4 is 4 bytes/char, so CHAR(32)*4 + VARCHAR(512)*4 = 128 + 2048 =
-- 2176 bytes, under the 3072-byte InnoDB limit (assuming
-- innodb_large_prefix / innodb_file_format defaults on MySQL 5.7+/MariaDB
-- 10.2+, which is universal on any currently supported version).

CREATE TABLE users (
    id            CHAR(32) NOT NULL PRIMARY KEY,
    email         VARCHAR(255) NOT NULL COLLATE utf8mb4_general_ci,
    password_hash VARCHAR(255) NOT NULL,
    full_name     VARCHAR(255) NOT NULL DEFAULT '',
    is_admin      TINYINT(1) NOT NULL DEFAULT 0,
    enabled       TINYINT(1) NOT NULL DEFAULT 1,
    max_item_size BIGINT NOT NULL DEFAULT 0,
    created_time  BIGINT NOT NULL,
    updated_time  BIGINT NOT NULL,
    UNIQUE KEY idx_users_email (email)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

CREATE TABLE sessions (
    id           CHAR(32) NOT NULL PRIMARY KEY,
    user_id      CHAR(32) NOT NULL,
    kind         INTEGER NOT NULL DEFAULT 1,
    csrf_token   VARCHAR(255) NOT NULL DEFAULT '',
    created_time BIGINT NOT NULL,
    updated_time BIGINT NOT NULL,
    KEY idx_sessions_user (user_id),
    KEY idx_sessions_created (created_time),
    CONSTRAINT fk_sessions_user FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

-- content holds the exact bytes the client uploaded. jop_* columns are
-- extracted from the serialized props tail of Joplin items and are
-- zero-valued for raw blobs (".resource/<id>", "info.json", ...).
CREATE TABLE items (
    id                     CHAR(32) NOT NULL PRIMARY KEY,
    user_id                CHAR(32) NOT NULL,
    name                   VARCHAR(512) NOT NULL,
    content                LONGBLOB NOT NULL,
    content_size           BIGINT NOT NULL,
    jop_id                 CHAR(32) NOT NULL DEFAULT '',
    jop_parent_id          CHAR(32) NOT NULL DEFAULT '',
    jop_share_id           VARCHAR(255) NOT NULL DEFAULT '',
    jop_type               INTEGER NOT NULL DEFAULT 0,
    jop_encryption_applied TINYINT(1) NOT NULL DEFAULT 0,
    jop_updated_time       BIGINT NOT NULL DEFAULT 0,
    created_time           BIGINT NOT NULL,
    updated_time           BIGINT NOT NULL,
    UNIQUE KEY idx_items_user_name (user_id, name),
    KEY idx_items_user_jop_id (user_id, jop_id),
    KEY idx_items_user_jop_type (user_id, jop_type),
    CONSTRAINT fk_items_user FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

-- counter gives total ordering for delta pagination; id is the opaque
-- cursor value handed to clients. Delete rows outlive their item row.
CREATE TABLE changes (
    counter      BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
    id           CHAR(32) NOT NULL,
    user_id      CHAR(32) NOT NULL,
    item_id      CHAR(32) NOT NULL,
    item_name    VARCHAR(512) NOT NULL,
    type         INTEGER NOT NULL,
    created_time BIGINT NOT NULL,
    UNIQUE KEY idx_changes_id (id),
    KEY idx_changes_user_counter (user_id, counter),
    KEY idx_changes_item (item_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

CREATE TABLE locks (
    user_id      CHAR(32) NOT NULL,
    lock_type    INTEGER NOT NULL,
    client_type  INTEGER NOT NULL,
    client_id    VARCHAR(255) NOT NULL,
    id           CHAR(32) NOT NULL,
    updated_time BIGINT NOT NULL,
    PRIMARY KEY (user_id, lock_type, client_type, client_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
