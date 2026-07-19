package sqldb

import (
	"context"
	"database/sql"
	"errors"

	"curtisanalytical.com/noplin/internal/model"
)

// --- recovery codes --------------------------------------------------------

const recoveryCodeCols = `id, user_id, code_hash, used, created_time`

// CreateRecoveryCodes inserts a batch of one-time recovery codes.
func (q *queries) CreateRecoveryCodes(ctx context.Context, codes []model.RecoveryCode) error {
	for i := range codes {
		c := codes[i]
		_, err := q.exec(ctx,
			`INSERT INTO recovery_codes (`+recoveryCodeCols+`) VALUES (?,?,?,?,?)`,
			c.ID, c.UserID, c.CodeHash, c.Used, c.CreatedTime)
		if err != nil {
			return q.mapErr(err)
		}
	}
	return nil
}

// RecoveryCodesByUser returns every recovery code (used and unused) for a user.
func (q *queries) RecoveryCodesByUser(ctx context.Context, userID string) ([]model.RecoveryCode, error) {
	rows, err := q.query(ctx,
		`SELECT `+recoveryCodeCols+` FROM recovery_codes WHERE user_id = ? ORDER BY created_time`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.RecoveryCode
	for rows.Next() {
		var c model.RecoveryCode
		if err := rows.Scan(&c.ID, &c.UserID, &c.CodeHash, &c.Used, &c.CreatedTime); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// MarkRecoveryCodeUsed consumes a single recovery code.
func (q *queries) MarkRecoveryCodeUsed(ctx context.Context, id string) error {
	_, err := q.exec(ctx, `UPDATE recovery_codes SET used = ? WHERE id = ?`, true, id)
	return err
}

// DeleteRecoveryCodesByUser removes every recovery code for a user (on
// re-enrollment, disable, or admin reset).
func (q *queries) DeleteRecoveryCodesByUser(ctx context.Context, userID string) error {
	_, err := q.exec(ctx, `DELETE FROM recovery_codes WHERE user_id = ?`, userID)
	return err
}

// --- password-reset tokens -------------------------------------------------

const resetTokenCols = `id, user_id, token_hash, used, expires_time, created_time`

func (q *queries) CreatePasswordResetToken(ctx context.Context, t *model.PasswordResetToken) error {
	_, err := q.exec(ctx,
		`INSERT INTO password_reset_tokens (`+resetTokenCols+`) VALUES (?,?,?,?,?,?)`,
		t.ID, t.UserID, t.TokenHash, t.Used, t.ExpiresTime, t.CreatedTime)
	return q.mapErr(err)
}

func (q *queries) PasswordResetTokenByHash(ctx context.Context, hash string) (*model.PasswordResetToken, error) {
	var t model.PasswordResetToken
	err := q.queryRow(ctx,
		`SELECT `+resetTokenCols+` FROM password_reset_tokens WHERE token_hash = ?`, hash).
		Scan(&t.ID, &t.UserID, &t.TokenHash, &t.Used, &t.ExpiresTime, &t.CreatedTime)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func (q *queries) MarkPasswordResetTokenUsed(ctx context.Context, id string) error {
	_, err := q.exec(ctx, `UPDATE password_reset_tokens SET used = ? WHERE id = ?`, true, id)
	return err
}

// DeletePasswordResetTokensByUser clears any outstanding tokens for a user,
// so issuing a new one (or completing a reset) invalidates the rest.
func (q *queries) DeletePasswordResetTokensByUser(ctx context.Context, userID string) error {
	_, err := q.exec(ctx, `DELETE FROM password_reset_tokens WHERE user_id = ?`, userID)
	return err
}
