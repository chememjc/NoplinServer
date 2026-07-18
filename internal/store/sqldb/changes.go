package sqldb

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"curtisanalytical.com/noplin/internal/model"
)

const changeCols = `counter, id, user_id, item_id, item_name, type, previous_share_id, created_time`

func scanChange(row interface{ Scan(...any) error }) (*model.Change, error) {
	var c model.Change
	err := row.Scan(&c.Counter, &c.ID, &c.UserID, &c.ItemID, &c.ItemName, &c.Type,
		&c.PreviousShareID, &c.CreatedTime)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

func (q *queries) InsertChange(ctx context.Context, ch *model.Change) error {
	_, err := q.exec(ctx,
		`INSERT INTO changes (id, user_id, item_id, item_name, type, previous_share_id, created_time)
		 VALUES (?,?,?,?,?,?,?)`,
		ch.ID, ch.UserID, ch.ItemID, ch.ItemName, ch.Type, ch.PreviousShareID, ch.CreatedTime)
	return q.mapErr(err)
}

// InsertChanges writes several change rows in one multi-row INSERT (the
// fan-out of a single item mutation to every audience member).
func (q *queries) InsertChanges(ctx context.Context, chs []model.Change) error {
	if len(chs) == 0 {
		return nil
	}
	const rowCols = 7
	var b strings.Builder
	b.WriteString(`INSERT INTO changes (id, user_id, item_id, item_name, type, previous_share_id, created_time) VALUES `)
	args := make([]any, 0, len(chs)*rowCols)
	for i, ch := range chs {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString("(?,?,?,?,?,?,?)")
		args = append(args, ch.ID, ch.UserID, ch.ItemID, ch.ItemName, ch.Type, ch.PreviousShareID, ch.CreatedTime)
	}
	_, err := q.exec(ctx, b.String(), args...)
	return q.mapErr(err)
}

func (q *queries) ChangeByID(ctx context.Context, id string) (*model.Change, error) {
	return scanChange(q.queryRow(ctx,
		`SELECT `+changeCols+` FROM changes WHERE id = ?`, id))
}

func (q *queries) ChangesAfter(ctx context.Context, userID string, afterCounter int64, limit int) ([]model.Change, error) {
	return q.scanChanges(ctx,
		`SELECT `+changeCols+` FROM changes WHERE user_id = ? AND counter > ?
		 ORDER BY counter LIMIT ?`, userID, afterCounter, limit)
}

// ChangesAfterGlobal returns changes across all users after a counter, for the
// share reconciler's log walk.
func (q *queries) ChangesAfterGlobal(ctx context.Context, afterCounter int64, limit int) ([]model.Change, error) {
	return q.scanChanges(ctx,
		`SELECT `+changeCols+` FROM changes WHERE counter > ? ORDER BY counter LIMIT ?`,
		afterCounter, limit)
}

func (q *queries) scanChanges(ctx context.Context, query string, args ...any) ([]model.Change, error) {
	rows, err := q.query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Change
	for rows.Next() {
		c, err := scanChange(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

// PruneSupersededChanges removes update-type change rows older than `before`
// that have been superseded by a newer change FOR THE SAME ITEM AND USER.
// The per-user scope matters under fan-out: one item has a row per audience
// member, and user A's newer row must not justify pruning user B's only row.
// Create and delete rows are always kept so full resyncs stay correct.
func (q *queries) PruneSupersededChanges(ctx context.Context, before int64) (int64, error) {
	res, err := q.exec(ctx,
		`DELETE FROM changes WHERE type = ? AND created_time < ?
		 AND EXISTS (SELECT 1 FROM changes c2
		             WHERE c2.item_id = changes.item_id AND c2.user_id = changes.user_id
		               AND c2.counter > changes.counter)`,
		model.ChangeUpdate, before)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
