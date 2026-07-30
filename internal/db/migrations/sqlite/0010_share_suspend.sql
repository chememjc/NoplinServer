-- Share suspension (SQLite).
--
-- shares.suspended lets an owner pause a share without tearing it down:
-- recipients (type 100) and public visitors (type 1) are denied access as if
-- the share did not exist, but every setting and invitation survives for a
-- later resume. 0 = active, 1 = suspended. Enforced at read time in the
-- access-resolution paths, never by deleting rows.
ALTER TABLE shares ADD COLUMN suspended INTEGER NOT NULL DEFAULT 0;
