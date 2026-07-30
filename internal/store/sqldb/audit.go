package sqldb

import (
	"context"

	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/store"
)

// AppendAudit inserts an audit-log row. The id is assigned by the database.
func (q *queries) AppendAudit(ctx context.Context, e *model.AuditEntry) error {
	_, err := q.exec(ctx,
		`INSERT INTO audit_log (actor_user_id, actor_email, action, target, detail, ip, created_time)
		 VALUES (?,?,?,?,?,?,?)`,
		e.ActorUserID, e.ActorEmail, e.Action, e.Target, e.Detail, e.IP, e.CreatedTime)
	return err
}

// AuditPage returns audit rows newest-first, filtered and keyset-paginated by
// f. It builds the WHERE clause dynamically from the non-empty filter fields;
// all fragments use "?" placeholders so the dialect rebinds them uniformly.
func (q *queries) AuditPage(ctx context.Context, f store.AuditFilter) ([]model.AuditEntry, error) {
	sqlStr := `SELECT id, actor_user_id, actor_email, action, target, detail, ip, created_time FROM audit_log WHERE 1=1`
	var args []any
	if f.Actor != "" {
		sqlStr += ` AND (actor_user_id = ? OR actor_email = ?)`
		args = append(args, f.Actor, f.Actor)
	}
	if f.Action != "" {
		sqlStr += ` AND action = ?`
		args = append(args, f.Action)
	}
	if f.BeforeID > 0 {
		sqlStr += ` AND id < ?`
		args = append(args, f.BeforeID)
	}
	limit := f.Limit
	if limit <= 0 {
		limit = 50
	}
	sqlStr += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit)

	rows, err := q.query(ctx, sqlStr, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.AuditEntry
	for rows.Next() {
		var e model.AuditEntry
		if err := rows.Scan(&e.ID, &e.ActorUserID, &e.ActorEmail, &e.Action,
			&e.Target, &e.Detail, &e.IP, &e.CreatedTime); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// AuditBefore returns up to limit rows older than cutoff with id > afterID,
// id-ascending — the batched cursor a trim export walks.
func (q *queries) AuditBefore(ctx context.Context, cutoff, afterID int64, limit int) ([]model.AuditEntry, error) {
	if limit <= 0 {
		limit = 500
	}
	rows, err := q.query(ctx,
		`SELECT id, actor_user_id, actor_email, action, target, detail, ip, created_time
		 FROM audit_log WHERE created_time < ? AND id > ? ORDER BY id ASC LIMIT ?`,
		cutoff, afterID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.AuditEntry
	for rows.Next() {
		var e model.AuditEntry
		if err := rows.Scan(&e.ID, &e.ActorUserID, &e.ActorEmail, &e.Action,
			&e.Target, &e.Detail, &e.IP, &e.CreatedTime); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// DeleteAuditBefore removes rows older than cutoff with id <= maxID and
// returns the count. Both bounds are required: maxID pins the delete to the
// exact set an export archived.
func (q *queries) DeleteAuditBefore(ctx context.Context, cutoff, maxID int64) (int64, error) {
	res, err := q.exec(ctx,
		`DELETE FROM audit_log WHERE created_time < ? AND id <= ?`,
		cutoff, maxID)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
