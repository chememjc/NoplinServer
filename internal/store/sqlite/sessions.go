package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"curtisanalytical.com/noplin/internal/model"
)

const sessionCols = `id, user_id, kind, csrf_token, created_time, updated_time`

func (q *queries) CreateSession(ctx context.Context, s *model.Session) error {
	_, err := q.db.ExecContext(ctx,
		`INSERT INTO sessions (`+sessionCols+`) VALUES (?,?,?,?,?,?)`,
		s.ID, s.UserID, s.Kind, s.CSRFToken, s.CreatedTime, s.UpdatedTime)
	return mapErr(err)
}

func (q *queries) SessionByID(ctx context.Context, id string) (*model.Session, error) {
	var s model.Session
	err := q.db.QueryRowContext(ctx,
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
	_, err := q.db.ExecContext(ctx, `DELETE FROM sessions WHERE id = ?`, id)
	return err
}

func (q *queries) DeleteSessionsBefore(ctx context.Context, cutoff int64) (int64, error) {
	res, err := q.db.ExecContext(ctx, `DELETE FROM sessions WHERE created_time < ?`, cutoff)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
