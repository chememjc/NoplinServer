package sqldb

import (
	"context"
	"database/sql"
	"errors"

	"curtisanalytical.com/noplin/internal/model"
)

const shareCols = `id, owner_id, item_id, type, folder_id, note_id, master_key_id, is_recursive,
	password_hash, expires_time, created_time, updated_time`

func scanShare(row interface{ Scan(...any) error }) (*model.Share, error) {
	var s model.Share
	err := row.Scan(&s.ID, &s.OwnerID, &s.ItemID, &s.Type, &s.FolderID, &s.NoteID,
		&s.MasterKeyID, &s.Recursive, &s.PasswordHash, &s.ExpiresTime, &s.CreatedTime, &s.UpdatedTime)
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
		`INSERT INTO shares (`+shareCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
		s.ID, s.OwnerID, s.ItemID, s.Type, s.FolderID, s.NoteID, s.MasterKeyID, s.Recursive,
		s.PasswordHash, s.ExpiresTime, s.CreatedTime, s.UpdatedTime)
	return q.mapErr(err)
}

func (q *queries) UpdateShare(ctx context.Context, s *model.Share) error {
	_, err := q.exec(ctx,
		`UPDATE shares SET master_key_id=?, is_recursive=?, password_hash=?, expires_time=?, updated_time=?
		 WHERE id=?`,
		s.MasterKeyID, s.Recursive, s.PasswordHash, s.ExpiresTime, s.UpdatedTime, s.ID)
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
