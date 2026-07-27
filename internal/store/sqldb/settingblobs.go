package sqldb

import (
	"context"
	"database/sql"
	"errors"

	"curtisanalytical.com/noplin/internal/model"
)

// SettingBlobGet reads a binary settings value. It returns (nil, nil) when
// key is absent, matching the other pointer-returning lookup methods (see
// ItemByName).
func (q *queries) SettingBlobGet(ctx context.Context, key string) (*model.SettingBlob, error) {
	var b model.SettingBlob
	b.Key = key
	err := q.queryRow(ctx, `SELECT mime, content, updated_time FROM setting_blobs WHERE skey = ?`, key).
		Scan(&b.Mime, &b.Content, &b.UpdatedTime)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &b, nil
}

var settingBlobCols = []string{"skey", "mime", "content", "updated_time"}
var settingBlobConflictCols = []string{"skey"}

// SettingBlobSet inserts or updates a binary settings value.
func (q *queries) SettingBlobSet(ctx context.Context, b *model.SettingBlob) error {
	sqlStr := q.d.Upsert("setting_blobs", settingBlobCols, settingBlobConflictCols, []string{"mime", "content", "updated_time"})
	_, err := q.exec(ctx, sqlStr, b.Key, b.Mime, b.Content, b.UpdatedTime)
	return err
}

// SettingBlobDelete removes a binary settings value. Deleting a missing key
// is a no-op.
func (q *queries) SettingBlobDelete(ctx context.Context, key string) error {
	_, err := q.exec(ctx, `DELETE FROM setting_blobs WHERE skey = ?`, key)
	return err
}
