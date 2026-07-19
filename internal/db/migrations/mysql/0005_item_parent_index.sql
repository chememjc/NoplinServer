-- Index items by jop_parent_id (MySQL/MariaDB). See
-- sqlite/0005_item_parent_index.sql for the design notes.
CREATE INDEX idx_items_jop_parent ON items(jop_parent_id);
