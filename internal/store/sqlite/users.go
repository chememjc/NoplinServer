package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"curtisanalytical.com/noplin/internal/model"
)

const userCols = `id, email, password_hash, full_name, is_admin, enabled, max_item_size, created_time, updated_time`

func scanUser(row interface{ Scan(...any) error }) (*model.User, error) {
	var u model.User
	err := row.Scan(&u.ID, &u.Email, &u.PasswordHash, &u.FullName, &u.IsAdmin,
		&u.Enabled, &u.MaxItemSize, &u.CreatedTime, &u.UpdatedTime)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &u, nil
}

func (q *queries) CreateUser(ctx context.Context, u *model.User) error {
	_, err := q.db.ExecContext(ctx,
		`INSERT INTO users (`+userCols+`) VALUES (?,?,?,?,?,?,?,?,?)`,
		u.ID, u.Email, u.PasswordHash, u.FullName, u.IsAdmin,
		u.Enabled, u.MaxItemSize, u.CreatedTime, u.UpdatedTime)
	return mapErr(err)
}

func (q *queries) UserByEmail(ctx context.Context, email string) (*model.User, error) {
	return scanUser(q.db.QueryRowContext(ctx,
		`SELECT `+userCols+` FROM users WHERE email = ?`, email))
}

func (q *queries) UserByID(ctx context.Context, id string) (*model.User, error) {
	return scanUser(q.db.QueryRowContext(ctx,
		`SELECT `+userCols+` FROM users WHERE id = ?`, id))
}

func (q *queries) UpdateUser(ctx context.Context, u *model.User) error {
	_, err := q.db.ExecContext(ctx,
		`UPDATE users SET email=?, password_hash=?, full_name=?, is_admin=?, enabled=?,
		 max_item_size=?, updated_time=? WHERE id=?`,
		u.Email, u.PasswordHash, u.FullName, u.IsAdmin, u.Enabled,
		u.MaxItemSize, u.UpdatedTime, u.ID)
	return mapErr(err)
}

func (q *queries) ListUsers(ctx context.Context) ([]model.User, error) {
	rows, err := q.db.QueryContext(ctx,
		`SELECT `+userCols+` FROM users ORDER BY email`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *u)
	}
	return out, rows.Err()
}
