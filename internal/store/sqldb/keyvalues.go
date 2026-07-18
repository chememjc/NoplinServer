package sqldb

import (
	"context"
	"database/sql"
	"errors"
)

// KVGet reads a key_values entry. ok is false when the key is absent.
func (q *queries) KVGet(ctx context.Context, key string) (value string, ok bool, err error) {
	err = q.queryRow(ctx, `SELECT value FROM key_values WHERE kv_key = ?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return value, true, nil
}

var kvCols = []string{"kv_key", "value", "updated_time"}
var kvConflictCols = []string{"kv_key"}

// KVSet inserts or updates a key_values entry.
func (q *queries) KVSet(ctx context.Context, key, value string, now int64) error {
	sqlStr := q.d.Upsert("key_values", kvCols, kvConflictCols, []string{"value", "updated_time"})
	_, err := q.exec(ctx, sqlStr, key, value, now)
	return err
}
