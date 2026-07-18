package sqldb

import (
	"context"

	"curtisanalytical.com/noplin/internal/model"
)

const lockCols = `id, user_id, lock_type, client_type, client_id, updated_time`

func (q *queries) Locks(ctx context.Context, userID string, activeSince int64) ([]model.Lock, error) {
	rows, err := q.query(ctx,
		`SELECT `+lockCols+` FROM locks WHERE user_id = ? AND updated_time >= ?
		 ORDER BY updated_time, client_id`, userID, activeSince)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Lock
	for rows.Next() {
		var l model.Lock
		if err := rows.Scan(&l.ID, &l.UserID, &l.Type, &l.ClientType, &l.ClientID, &l.UpdatedTime); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// UpsertLock inserts the lock or, if the (user, type, clientType, clientId)
// row exists, refreshes its updated_time while keeping the original lock id.
var lockUpsertCols = []string{"user_id", "lock_type", "client_type", "client_id", "id", "updated_time"}
var lockConflictCols = []string{"user_id", "lock_type", "client_type", "client_id"}

func (q *queries) UpsertLock(ctx context.Context, l *model.Lock) error {
	sqlStr := q.d.Upsert("locks", lockUpsertCols, lockConflictCols, []string{"updated_time"})
	_, err := q.exec(ctx, sqlStr,
		l.UserID, l.Type, l.ClientType, l.ClientID, l.ID, l.UpdatedTime)
	return err
}

func (q *queries) DeleteLock(ctx context.Context, userID string, t model.LockType, ct model.ClientType, clientID string) error {
	_, err := q.exec(ctx,
		`DELETE FROM locks WHERE user_id = ? AND lock_type = ? AND client_type = ? AND client_id = ?`,
		userID, t, ct, clientID)
	return err
}

func (q *queries) DeleteLocksBefore(ctx context.Context, userID string, cutoff int64) error {
	_, err := q.exec(ctx,
		`DELETE FROM locks WHERE user_id = ? AND updated_time < ?`, userID, cutoff)
	return err
}
