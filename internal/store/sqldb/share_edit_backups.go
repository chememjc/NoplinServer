package sqldb

import (
	"context"
	"database/sql"
	"errors"

	"curtisanalytical.com/noplin/internal/model"
)

// Share edit backups: the per-publish-share undo slot for anonymous edits.
// At most one row per share (share_id is the primary key).

func (q *queries) ShareEditBackupGet(ctx context.Context, shareID string) (*model.ShareEditBackup, error) {
	var b model.ShareEditBackup
	err := q.queryRow(ctx,
		`SELECT share_id, body, source_updated_time, created_time
		 FROM share_edit_backups WHERE share_id = ?`, shareID).
		Scan(&b.ShareID, &b.Body, &b.SourceUpdatedTime, &b.CreatedTime)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &b, nil
}

func (q *queries) ShareEditBackupUpsert(ctx context.Context, b *model.ShareEditBackup) error {
	// body is NOT NULL in every dialect, but database/sql maps a nil []byte to
	// SQL NULL; normalize so a future caller with an empty body can't turn
	// this into a constraint-violation 500.
	body := b.Body
	if body == nil {
		body = []byte{}
	}
	// Portable delete-then-insert upsert: always runs inside the caller's
	// write transaction, so the pair is atomic on every dialect without
	// ON CONFLICT / ON DUPLICATE KEY divergence.
	if _, err := q.exec(ctx, `DELETE FROM share_edit_backups WHERE share_id = ?`, b.ShareID); err != nil {
		return err
	}
	_, err := q.exec(ctx,
		`INSERT INTO share_edit_backups (share_id, body, source_updated_time, created_time)
		 VALUES (?,?,?,?)`,
		b.ShareID, body, b.SourceUpdatedTime, b.CreatedTime)
	return q.mapErr(err)
}

func (q *queries) ShareEditBackupDelete(ctx context.Context, shareID string) error {
	_, err := q.exec(ctx, `DELETE FROM share_edit_backups WHERE share_id = ?`, shareID)
	return err
}
