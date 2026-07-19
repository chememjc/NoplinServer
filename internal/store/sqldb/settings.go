package sqldb

import (
	"context"
	"database/sql"
	"errors"
)

// SettingGet reads a settings entry. ok is false when the key is absent.
func (q *queries) SettingGet(ctx context.Context, key string) (value string, ok bool, err error) {
	err = q.queryRow(ctx, `SELECT svalue FROM settings WHERE skey = ?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return value, true, nil
}

// SettingAll returns every settings override as a key->value map.
func (q *queries) SettingAll(ctx context.Context) (map[string]string, error) {
	rows, err := q.query(ctx, `SELECT skey, svalue FROM settings`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}

var settingCols = []string{"skey", "svalue", "updated_time"}
var settingConflictCols = []string{"skey"}

// SettingSet inserts or updates a settings entry.
func (q *queries) SettingSet(ctx context.Context, key, value string, now int64) error {
	sqlStr := q.d.Upsert("settings", settingCols, settingConflictCols, []string{"svalue", "updated_time"})
	_, err := q.exec(ctx, sqlStr, key, value, now)
	return err
}

// SettingDelete removes a settings override, reverting the key to its config
// default. Deleting a missing key is a no-op.
func (q *queries) SettingDelete(ctx context.Context, key string) error {
	_, err := q.exec(ctx, `DELETE FROM settings WHERE skey = ?`, key)
	return err
}
