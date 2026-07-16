package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"curtisanalytical.com/noplin/internal/model"
)

const itemCols = `id, user_id, name, content, content_size, jop_id, jop_parent_id,
	jop_share_id, jop_type, jop_encryption_applied, jop_updated_time, created_time, updated_time`

// itemMetaCols selects a zero-length blob in place of content so Item scans
// uniformly while metadata queries skip loading blobs.
const itemMetaCols = `id, user_id, name, X'' AS content, content_size, jop_id, jop_parent_id,
	jop_share_id, jop_type, jop_encryption_applied, jop_updated_time, created_time, updated_time`

func scanItem(row interface{ Scan(...any) error }) (*model.Item, error) {
	var it model.Item
	err := row.Scan(&it.ID, &it.UserID, &it.Name, &it.Content, &it.ContentSize,
		&it.JopID, &it.JopParentID, &it.JopShareID, &it.JopType,
		&it.JopEncryptionApplied, &it.JopUpdatedTime, &it.CreatedTime, &it.UpdatedTime)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &it, nil
}

func (q *queries) scanItems(ctx context.Context, query string, args ...any) ([]model.Item, error) {
	rows, err := q.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Item
	for rows.Next() {
		it, err := scanItem(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *it)
	}
	return out, rows.Err()
}

func (q *queries) ItemByName(ctx context.Context, userID, name string) (*model.Item, error) {
	return scanItem(q.db.QueryRowContext(ctx,
		`SELECT `+itemCols+` FROM items WHERE user_id = ? AND name = ?`, userID, name))
}

func (q *queries) ItemMetaByName(ctx context.Context, userID, name string) (*model.Item, error) {
	return scanItem(q.db.QueryRowContext(ctx,
		`SELECT `+itemMetaCols+` FROM items WHERE user_id = ? AND name = ?`, userID, name))
}

func (q *queries) CreateItem(ctx context.Context, it *model.Item) error {
	_, err := q.db.ExecContext(ctx,
		`INSERT INTO items (`+itemCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		it.ID, it.UserID, it.Name, it.Content, it.ContentSize, it.JopID, it.JopParentID,
		it.JopShareID, it.JopType, it.JopEncryptionApplied, it.JopUpdatedTime,
		it.CreatedTime, it.UpdatedTime)
	return mapErr(err)
}

func (q *queries) UpdateItem(ctx context.Context, it *model.Item) error {
	_, err := q.db.ExecContext(ctx,
		`UPDATE items SET content=?, content_size=?, jop_id=?, jop_parent_id=?, jop_share_id=?,
		 jop_type=?, jop_encryption_applied=?, jop_updated_time=?, updated_time=?
		 WHERE user_id=? AND name=?`,
		it.Content, it.ContentSize, it.JopID, it.JopParentID, it.JopShareID,
		it.JopType, it.JopEncryptionApplied, it.JopUpdatedTime, it.UpdatedTime,
		it.UserID, it.Name)
	return mapErr(err)
}

func (q *queries) DeleteItem(ctx context.Context, userID, name string) error {
	_, err := q.db.ExecContext(ctx,
		`DELETE FROM items WHERE user_id = ? AND name = ?`, userID, name)
	return err
}

func (q *queries) ItemMetasByPrefix(ctx context.Context, userID, prefix string, limit, offset int) ([]model.Item, error) {
	// ESCAPE so literal % and _ in names cannot widen the match.
	pattern := escapeLike(prefix) + "%"
	return q.scanItems(ctx,
		`SELECT `+itemMetaCols+` FROM items WHERE user_id = ? AND name LIKE ? ESCAPE '\'
		 ORDER BY name LIMIT ? OFFSET ?`, userID, pattern, limit, offset)
}

func (q *queries) ItemMetasByJopType(ctx context.Context, userID string, jopType int) ([]model.Item, error) {
	return q.scanItems(ctx,
		`SELECT `+itemMetaCols+` FROM items WHERE user_id = ? AND jop_type = ? ORDER BY name`,
		userID, jopType)
}

func (q *queries) ItemByJopID(ctx context.Context, userID, jopID string) (*model.Item, error) {
	return scanItem(q.db.QueryRowContext(ctx,
		`SELECT `+itemCols+` FROM items WHERE user_id = ? AND jop_id = ?`, userID, jopID))
}

func (q *queries) ListItemMetas(ctx context.Context, userID string) ([]model.Item, error) {
	return q.scanItems(ctx,
		`SELECT `+itemMetaCols+` FROM items WHERE user_id = ? ORDER BY name`, userID)
}

func escapeLike(s string) string {
	var out []byte
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '%', '_', '\\':
			out = append(out, '\\')
		}
		out = append(out, s[i])
	}
	return string(out)
}
