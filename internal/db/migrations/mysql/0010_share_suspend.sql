-- Share suspension (MySQL/MariaDB).
-- See sqlite/0010_share_suspend.sql for the design notes.

ALTER TABLE shares ADD COLUMN suspended TINYINT(1) NOT NULL DEFAULT 0;
