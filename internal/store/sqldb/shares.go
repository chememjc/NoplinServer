package sqldb

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"curtisanalytical.com/noplin/internal/model"
)

const shareCols = `id, owner_id, item_id, type, folder_id, note_id, master_key_id, is_recursive,
	password_hash, expires_time, password_plain, allow_recipient_publish, allow_anonymous_edit,
	suspended, created_time, updated_time`

func scanShare(row interface{ Scan(...any) error }) (*model.Share, error) {
	var s model.Share
	err := row.Scan(&s.ID, &s.OwnerID, &s.ItemID, &s.Type, &s.FolderID, &s.NoteID,
		&s.MasterKeyID, &s.Recursive, &s.PasswordHash, &s.ExpiresTime,
		&s.PasswordPlain, &s.AllowRecipientPublish, &s.AllowAnonymousEdit,
		&s.Suspended, &s.CreatedTime, &s.UpdatedTime)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &s, nil
}

func (q *queries) CreateShare(ctx context.Context, s *model.Share) error {
	_, err := q.exec(ctx,
		`INSERT INTO shares (`+shareCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		s.ID, s.OwnerID, s.ItemID, s.Type, s.FolderID, s.NoteID, s.MasterKeyID, s.Recursive,
		s.PasswordHash, s.ExpiresTime, s.PasswordPlain, s.AllowRecipientPublish, s.AllowAnonymousEdit,
		s.Suspended, s.CreatedTime, s.UpdatedTime)
	return q.mapErr(err)
}

func (q *queries) UpdateShare(ctx context.Context, s *model.Share) error {
	_, err := q.exec(ctx,
		`UPDATE shares SET master_key_id=?, is_recursive=?, password_hash=?, expires_time=?,
		 password_plain=?, allow_recipient_publish=?, allow_anonymous_edit=?, suspended=?, updated_time=?
		 WHERE id=?`,
		s.MasterKeyID, s.Recursive, s.PasswordHash, s.ExpiresTime,
		s.PasswordPlain, s.AllowRecipientPublish, s.AllowAnonymousEdit, s.Suspended, s.UpdatedTime, s.ID)
	return err
}

func (q *queries) ShareByID(ctx context.Context, id string) (*model.Share, error) {
	return scanShare(q.queryRow(ctx, `SELECT `+shareCols+` FROM shares WHERE id = ?`, id))
}

func (q *queries) ShareByItem(ctx context.Context, ownerID, itemID string) (*model.Share, error) {
	return scanShare(q.queryRow(ctx,
		`SELECT `+shareCols+` FROM shares WHERE owner_id = ? AND item_id = ? LIMIT 1`, ownerID, itemID))
}

func (q *queries) ShareByFolder(ctx context.Context, ownerID, folderJopID string) (*model.Share, error) {
	return scanShare(q.queryRow(ctx,
		`SELECT `+shareCols+` FROM shares WHERE owner_id = ? AND folder_id = ? LIMIT 1`, ownerID, folderJopID))
}

func (q *queries) ShareByNote(ctx context.Context, ownerID, noteJopID string) (*model.Share, error) {
	return scanShare(q.queryRow(ctx,
		`SELECT `+shareCols+` FROM shares WHERE owner_id = ? AND note_id = ? AND type = ? LIMIT 1`,
		ownerID, noteJopID, model.ShareNote))
}

func (q *queries) SharesByOwner(ctx context.Context, ownerID string) ([]model.Share, error) {
	rows, err := q.query(ctx, `SELECT `+shareCols+` FROM shares WHERE owner_id = ? ORDER BY created_time`, ownerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Share
	for rows.Next() {
		s, err := scanShare(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *s)
	}
	return out, rows.Err()
}

func (q *queries) AllShares(ctx context.Context) ([]model.Share, error) {
	rows, err := q.query(ctx, `SELECT `+shareCols+` FROM shares ORDER BY created_time`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Share
	for rows.Next() {
		s, err := scanShare(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *s)
	}
	return out, rows.Err()
}

func (q *queries) DeleteShare(ctx context.Context, id string) error {
	_, err := q.exec(ctx, `DELETE FROM shares WHERE id = ?`, id)
	return err
}

// scanShares collects a multi-row share query.
func (q *queries) scanShares(ctx context.Context, query string, args ...any) ([]model.Share, error) {
	rows, err := q.query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Share
	for rows.Next() {
		s, err := scanShare(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *s)
	}
	return out, rows.Err()
}

// NoteSharesByJopID returns every publish (type 1) share for a note jop id,
// across owners. Jop ids can collide across accounts (export/import), so
// callers MUST authorization-filter the result by the underlying ItemID.
func (q *queries) NoteSharesByJopID(ctx context.Context, noteJopID string) ([]model.Share, error) {
	return q.scanShares(ctx,
		`SELECT `+shareCols+` FROM shares WHERE note_id = ? AND type = ? ORDER BY created_time`,
		noteJopID, model.ShareNote)
}

// SharesByItemID returns every share pointing at a server item id, across all
// owners (a recipient-created publish link has a different owner_id than the
// item). Used to tear publish/note-user links down when their item is deleted.
func (q *queries) SharesByItemID(ctx context.Context, itemID string) ([]model.Share, error) {
	return q.scanShares(ctx,
		`SELECT `+shareCols+` FROM shares WHERE item_id = ? ORDER BY created_time, id`, itemID)
}

// prefixedShareCols qualifies shareCols with a table alias for JOIN queries.
func prefixedShareCols(alias string) string {
	parts := strings.Split(shareCols, ",")
	for i, p := range parts {
		parts[i] = alias + "." + strings.TrimSpace(p)
	}
	return strings.Join(parts, ", ")
}

// NoteShareForViewer returns the note-user share (type 100) granting viewerID
// access to the note with the given jop id, along with the viewer's accepted
// membership. (nil, nil, nil) when no such grant exists.
func (q *queries) NoteShareForViewer(ctx context.Context, viewerID, noteJopID string) (*model.Share, *model.ShareUser, error) {
	row := q.queryRow(ctx,
		`SELECT `+prefixedShareCols("s")+`, su.id, su.share_id, su.user_id, su.status,
		        su.master_key, su.can_write, su.created_time, su.updated_time
		 FROM share_users su JOIN shares s ON s.id = su.share_id
		 WHERE su.user_id = ? AND su.status = ? AND s.type = ? AND s.note_id = ? AND s.suspended = ?
		 ORDER BY s.created_time, s.id LIMIT 1`,
		viewerID, model.ShareAccepted, model.ShareNoteUser, noteJopID, false)
	var s model.Share
	var su model.ShareUser
	err := row.Scan(&s.ID, &s.OwnerID, &s.ItemID, &s.Type, &s.FolderID, &s.NoteID,
		&s.MasterKeyID, &s.Recursive, &s.PasswordHash, &s.ExpiresTime,
		&s.PasswordPlain, &s.AllowRecipientPublish, &s.AllowAnonymousEdit,
		&s.Suspended, &s.CreatedTime, &s.UpdatedTime,
		&su.ID, &su.ShareID, &su.UserID, &su.Status, &su.MasterKey, &su.CanWrite,
		&su.CreatedTime, &su.UpdatedTime)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	return &s, &su, nil
}

// NoteUserSharesForViewer lists every note-user share (type 100) the viewer
// has accepted, with the viewer's write capability. Shares whose note no
// longer exists are excluded (the items join), so dangling grants confer
// nothing and never render.
func (q *queries) NoteUserSharesForViewer(ctx context.Context, viewerID string) ([]model.NoteShareGrant, error) {
	rows, err := q.query(ctx,
		`SELECT `+prefixedShareCols("s")+`, su.can_write
		 FROM share_users su
		 JOIN shares s ON s.id = su.share_id
		 JOIN items i  ON i.id = s.item_id
		 WHERE su.user_id = ? AND su.status = ? AND s.type = ? AND s.suspended = ?
		 ORDER BY s.created_time`,
		viewerID, model.ShareAccepted, model.ShareNoteUser, false)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.NoteShareGrant
	for rows.Next() {
		var g model.NoteShareGrant
		s := &g.Share
		if err := rows.Scan(&s.ID, &s.OwnerID, &s.ItemID, &s.Type, &s.FolderID, &s.NoteID,
			&s.MasterKeyID, &s.Recursive, &s.PasswordHash, &s.ExpiresTime,
			&s.PasswordPlain, &s.AllowRecipientPublish, &s.AllowAnonymousEdit,
			&s.Suspended, &s.CreatedTime, &s.UpdatedTime, &g.CanWrite); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// NoteUserSharesByOwner lists the owner's note-user shares (type 100) whose
// note still exists. Joining on the immutable items.id (= shares.item_id)
// rather than (owner_id, jop_id) both survives a recipient-owned share row
// and cannot multiply rows, since items.id is a primary key.
func (q *queries) NoteUserSharesByOwner(ctx context.Context, ownerID string) ([]model.Share, error) {
	return q.scanShares(ctx,
		`SELECT `+prefixedShareCols("s")+`
		 FROM shares s JOIN items i ON i.id = s.item_id
		 WHERE s.owner_id = ? AND s.type = ? ORDER BY s.created_time, s.id`,
		ownerID, model.ShareNoteUser)
}

// PublishedSharesByOwner lists the owner's publish shares (type 1) whose note
// still exists. See NoteUserSharesByOwner for why the join keys on items.id;
// here it also makes a recipient-created publish link (owner_id = recipient,
// item owned by the note's owner) correctly appear in the owner's list.
func (q *queries) PublishedSharesByOwner(ctx context.Context, ownerID string) ([]model.Share, error) {
	return q.scanShares(ctx,
		`SELECT `+prefixedShareCols("s")+`
		 FROM shares s JOIN items i ON i.id = s.item_id
		 WHERE s.owner_id = ? AND s.type = ? ORDER BY s.created_time, s.id`,
		ownerID, model.ShareNote)
}

func (q *queries) countShares(ctx context.Context, query string, args ...any) (int64, error) {
	var n int64
	if err := q.queryRow(ctx, query, args...).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// CountNoteSharesToViewer counts live notes shared TO the viewer (type 100).
func (q *queries) CountNoteSharesToViewer(ctx context.Context, viewerID string) (int64, error) {
	// A suspended share is invisible to its recipient, so it must not inflate
	// the "Shared with me" badge either.
	return q.countShares(ctx,
		`SELECT COUNT(*) FROM share_users su
		 JOIN shares s ON s.id = su.share_id
		 JOIN items i  ON i.id = s.item_id
		 WHERE su.user_id = ? AND su.status = ? AND s.type = ? AND s.suspended = ?`,
		viewerID, model.ShareAccepted, model.ShareNoteUser, false)
}

// CountNoteSharesByOwner counts the owner's live note-user shares (type 100).
func (q *queries) CountNoteSharesByOwner(ctx context.Context, ownerID string) (int64, error) {
	return q.countShares(ctx,
		`SELECT COUNT(*) FROM shares s
		 JOIN items i ON i.id = s.item_id
		 WHERE s.owner_id = ? AND s.type = ?`,
		ownerID, model.ShareNoteUser)
}

// CountPublishedSharesByOwner counts the owner's live publish shares (type 1).
func (q *queries) CountPublishedSharesByOwner(ctx context.Context, ownerID string) (int64, error) {
	return q.countShares(ctx,
		`SELECT COUNT(*) FROM shares s
		 JOIN items i ON i.id = s.item_id
		 WHERE s.owner_id = ? AND s.type = ?`,
		ownerID, model.ShareNote)
}
