package sqldb

import (
	"context"
	"database/sql"
	"errors"

	"curtisanalytical.com/noplin/internal/model"
)

const sessionCols = `id, user_id, kind, csrf_token, created_time, updated_time`

func (q *queries) CreateSession(ctx context.Context, s *model.Session) error {
	_, err := q.exec(ctx,
		`INSERT INTO sessions (`+sessionCols+`) VALUES (?,?,?,?,?,?)`,
		s.ID, s.UserID, s.Kind, s.CSRFToken, s.CreatedTime, s.UpdatedTime)
	return q.mapErr(err)
}

func (q *queries) SessionByID(ctx context.Context, id string) (*model.Session, error) {
	var s model.Session
	err := q.queryRow(ctx,
		`SELECT `+sessionCols+` FROM sessions WHERE id = ?`, id).
		Scan(&s.ID, &s.UserID, &s.Kind, &s.CSRFToken, &s.CreatedTime, &s.UpdatedTime)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &s, nil
}

func (q *queries) DeleteSession(ctx context.Context, id string) error {
	_, err := q.exec(ctx, `DELETE FROM sessions WHERE id = ?`, id)
	return err
}

// DeleteSessionsByUser revokes every session for a user (on password change /
// admin reset), so a rotated credential actually evicts existing sessions.
func (q *queries) DeleteSessionsByUser(ctx context.Context, userID string) error {
	_, err := q.exec(ctx, `DELETE FROM sessions WHERE user_id = ?`, userID)
	return err
}

// CountActiveSessions returns the number of sessions created at or after
// cutoff (i.e. not yet expired), for the active-sessions metric gauge.
func (q *queries) CountActiveSessions(ctx context.Context, cutoff int64) (int64, error) {
	var n int64
	err := q.queryRow(ctx, `SELECT COUNT(*) FROM sessions WHERE created_time >= ?`, cutoff).Scan(&n)
	return n, err
}

func (q *queries) DeleteSessionsBefore(ctx context.Context, cutoff int64) (int64, error) {
	res, err := q.exec(ctx, `DELETE FROM sessions WHERE created_time < ?`, cutoff)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
