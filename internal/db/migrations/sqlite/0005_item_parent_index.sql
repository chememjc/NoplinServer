-- Index items by jop_parent_id (SQLite) so a folder's children can be listed
-- directly, backing the subtree walk used by scoped JEX export. Reads stay
-- access-scoped through the user_items join; this index only speeds the
-- parent filter.
CREATE INDEX idx_items_jop_parent ON items(jop_parent_id);
