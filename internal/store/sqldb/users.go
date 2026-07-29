package sqldb

import (
	"context"
	"database/sql"
	"errors"

	"curtisanalytical.com/noplin/internal/model"
)

// totpStepSkewSlack is how many TOTP steps ahead of a presented code a stored
// last_totp_step may be before it is treated as clock-jump garbage rather than
// a replay. Verification only accepts codes within ±1 step of now, so anything
// beyond a couple of steps could not have been produced legitimately.
const totpStepSkewSlack = 4

const userCols = `id, email, password_hash, full_name, is_admin, enabled, max_item_size, ` +
	`max_total_size, total_size, totp_secret, totp_enabled, totp_required, ` +
	`must_change_password, max_note_width, created_time, updated_time`

func scanUser(row interface{ Scan(...any) error }) (*model.User, error) {
	var u model.User
	err := row.Scan(&u.ID, &u.Email, &u.PasswordHash, &u.FullName, &u.IsAdmin,
		&u.Enabled, &u.MaxItemSize, &u.MaxTotalSize, &u.TotalSize, &u.TOTPSecret, &u.TOTPEnabled, &u.TOTPRequired,
		&u.MustChangePassword, &u.MaxNoteWidth,
		&u.CreatedTime, &u.UpdatedTime)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &u, nil
}

func (q *queries) CreateUser(ctx context.Context, u *model.User) error {
	_, err := q.exec(ctx,
		`INSERT INTO users (`+userCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		u.ID, u.Email, u.PasswordHash, u.FullName, u.IsAdmin,
		u.Enabled, u.MaxItemSize, u.MaxTotalSize, u.TotalSize, u.TOTPSecret, u.TOTPEnabled, u.TOTPRequired,
		u.MustChangePassword, u.MaxNoteWidth,
		u.CreatedTime, u.UpdatedTime)
	return q.mapErr(err)
}

func (q *queries) UserByEmail(ctx context.Context, email string) (*model.User, error) {
	return scanUser(q.queryRow(ctx,
		`SELECT `+userCols+` FROM users WHERE email = ?`, email))
}

func (q *queries) UserByID(ctx context.Context, id string) (*model.User, error) {
	return scanUser(q.queryRow(ctx,
		`SELECT `+userCols+` FROM users WHERE id = ?`, id))
}

func (q *queries) UpdateUser(ctx context.Context, u *model.User) error {
	_, err := q.exec(ctx,
		`UPDATE users SET email=?, password_hash=?, full_name=?, is_admin=?, enabled=?,
		 max_item_size=?, max_total_size=?, total_size=?, totp_secret=?, totp_enabled=?, totp_required=?,
		 must_change_password=?, max_note_width=?, updated_time=? WHERE id=?`,
		u.Email, u.PasswordHash, u.FullName, u.IsAdmin, u.Enabled,
		u.MaxItemSize, u.MaxTotalSize, u.TotalSize, u.TOTPSecret, u.TOTPEnabled, u.TOTPRequired,
		u.MustChangePassword, u.MaxNoteWidth, u.UpdatedTime, u.ID)
	return q.mapErr(err)
}

// AddUserTotalSize atomically adjusts users.total_size by delta. The atomic
// increment avoids a read-modify-write race across concurrent writes to
// different items owned by the same user.
func (q *queries) AddUserTotalSize(ctx context.Context, userID string, delta int64) error {
	_, err := q.exec(ctx, `UPDATE users SET total_size = total_size + ? WHERE id = ?`, delta, userID)
	return err
}

// ChargeUserTotalSize applies a positive delta subject to limit, atomically.
// The predicate lives in the UPDATE so the database, not the application,
// decides — concurrent transactions for the same owner therefore serialize on
// the row rather than all reading the same stale total and all succeeding.
func (q *queries) ChargeUserTotalSize(ctx context.Context, userID string, delta, limit int64) (bool, error) {
	res, err := q.exec(ctx,
		`UPDATE users SET total_size = total_size + ?
		 WHERE id = ? AND (? = 0 OR total_size + ? <= ?)`,
		delta, userID, limit, delta, limit)
	if err != nil {
		return false, q.mapErr(err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// ConsumeTOTPStep advances users.last_totp_step to step, but only if it is
// strictly newer than what is stored. The strict inequality is the replay
// check: a code from an already-consumed step (or an older one, which a
// clock-skew replay would present) affects no rows and is refused.
//
// The second disjunct self-heals a clock jump. If the server's clock was ever
// far ahead (a VM that booted before NTP settled), a successful login persists
// a step far in the future; once the clock is corrected every subsequent code
// would be `< last_totp_step` and the user would be permanently locked out of
// 2FA with no self-service recovery. A stored step more than totpStepSkewSlack
// ahead of the one being presented cannot have come from a real code, so it is
// treated as bogus and overwritten. The slack is small enough that it grants
// no replay window: a genuine replay is at most one step away.
func (q *queries) ConsumeTOTPStep(ctx context.Context, userID string, step int64) (bool, error) {
	res, err := q.exec(ctx,
		`UPDATE users SET last_totp_step = ?
		 WHERE id = ? AND (last_totp_step < ? OR last_totp_step > ?)`,
		step, userID, step, step+totpStepSkewSlack)
	if err != nil {
		return false, q.mapErr(err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

func (q *queries) ListUsers(ctx context.Context) ([]model.User, error) {
	rows, err := q.query(ctx,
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
