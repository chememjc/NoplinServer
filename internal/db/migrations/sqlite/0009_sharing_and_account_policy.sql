-- Sharing/publishing extensions and account password policy (SQLite).
-- All *_time columns are unix milliseconds.

-- users.must_change_password forces a password change at the next web login
-- and blocks sync-API logins until cleared (set for admin-issued temporary
-- passwords). users.max_note_width is the user's preferred note text width in
-- px (0 = use the system default; honored only while the admin allows
-- overrides).
ALTER TABLE users ADD COLUMN must_change_password INTEGER NOT NULL DEFAULT 0;
ALTER TABLE users ADD COLUMN max_note_width INTEGER NOT NULL DEFAULT 0;

-- shares.password_plain stores a publish-link password recoverably so the
-- link's owner can reveal it later ('' = none, or set before this feature
-- existed). password_hash remains the verification credential and the
-- unlock-cookie HMAC input; password_plain is display-only.
-- shares.allow_recipient_publish is a folder-share (type 3) opt-in letting
-- accepted recipients publish notes inside the share.
-- shares.allow_anonymous_edit is a publish-share (type 1) opt-in letting
-- anyone holding the (possibly password-protected) link edit the note body.
ALTER TABLE shares ADD COLUMN password_plain TEXT NOT NULL DEFAULT '';
ALTER TABLE shares ADD COLUMN allow_recipient_publish INTEGER NOT NULL DEFAULT 0;
ALTER TABLE shares ADD COLUMN allow_anonymous_edit INTEGER NOT NULL DEFAULT 0;

-- Undo slot for anonymous edits: at most one pre-anonymous snapshot per
-- publish share. body is the full serialized note content (same type as
-- items.content); source_updated_time is the items.updated_time produced by
-- the LAST anonymous edit, so an intervening owner/client write (different
-- updated_time) triggers a fresh snapshot before the next anonymous edit.
CREATE TABLE share_edit_backups (
    share_id            TEXT PRIMARY KEY,
    body                BLOB NOT NULL,
    source_updated_time INTEGER NOT NULL,
    created_time        INTEGER NOT NULL
);
