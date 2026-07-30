-- Share suspension (PostgreSQL).
-- See sqlite/0010_share_suspend.sql for the design notes.

ALTER TABLE shares ADD COLUMN suspended BOOLEAN NOT NULL DEFAULT FALSE;
