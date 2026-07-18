package sqldb

import (
	"context"
	"database/sql"
	"errors"

	"curtisanalytical.com/noplin/internal/model"
)

const shareUserCols = `id, share_id, user_id, status, master_key, can_write, created_time, updated_time`

func scanShareUser(row interface{ Scan(...any) error }) (*model.ShareUser, error) {
	var su model.ShareUser
	err := row.Scan(&su.ID, &su.ShareID, &su.UserID, &su.Status, &su.MasterKey,
		&su.CanWrite, &su.CreatedTime, &su.UpdatedTime)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &su, nil
}

func (q *queries) scanShareUsers(ctx context.Context, query string, args ...any) ([]model.ShareUser, error) {
	rows, err := q.query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.ShareUser
	for rows.Next() {
		su, err := scanShareUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *su)
	}
	return out, rows.Err()
}

func (q *queries) CreateShareUser(ctx context.Context, su *model.ShareUser) error {
	_, err := q.exec(ctx,
		`INSERT INTO share_users (`+shareUserCols+`) VALUES (?,?,?,?,?,?,?,?)`,
		su.ID, su.ShareID, su.UserID, su.Status, su.MasterKey, su.CanWrite,
		su.CreatedTime, su.UpdatedTime)
	return q.mapErr(err)
}

func (q *queries) UpdateShareUser(ctx context.Context, su *model.ShareUser) error {
	_, err := q.exec(ctx,
		`UPDATE share_users SET status=?, master_key=?, can_write=?, updated_time=? WHERE id=?`,
		su.Status, su.MasterKey, su.CanWrite, su.UpdatedTime, su.ID)
	return err
}

func (q *queries) ShareUserByID(ctx context.Context, id string) (*model.ShareUser, error) {
	return scanShareUser(q.queryRow(ctx, `SELECT `+shareUserCols+` FROM share_users WHERE id = ?`, id))
}

func (q *queries) ShareUserByShareAndUser(ctx context.Context, shareID, userID string) (*model.ShareUser, error) {
	return scanShareUser(q.queryRow(ctx,
		`SELECT `+shareUserCols+` FROM share_users WHERE share_id = ? AND user_id = ? LIMIT 1`,
		shareID, userID))
}

func (q *queries) ShareUsersByShare(ctx context.Context, shareID string) ([]model.ShareUser, error) {
	return q.scanShareUsers(ctx,
		`SELECT `+shareUserCols+` FROM share_users WHERE share_id = ? ORDER BY created_time`, shareID)
}

func (q *queries) ShareUsersByUser(ctx context.Context, userID string) ([]model.ShareUser, error) {
	return q.scanShareUsers(ctx,
		`SELECT `+shareUserCols+` FROM share_users WHERE user_id = ? ORDER BY created_time`, userID)
}

func (q *queries) DeleteShareUser(ctx context.Context, id string) error {
	_, err := q.exec(ctx, `DELETE FROM share_users WHERE id = ?`, id)
	return err
}

// AcceptedShareUserIDs returns the user ids of members who accepted the share.
// Callers append the share owner to form the full audience.
func (q *queries) AcceptedShareUserIDs(ctx context.Context, shareID string) ([]string, error) {
	rows, err := q.query(ctx,
		`SELECT user_id FROM share_users WHERE share_id = ? AND status = ?`, shareID, model.ShareAccepted)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
