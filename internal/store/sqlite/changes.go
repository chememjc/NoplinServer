package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"curtisanalytical.com/noplin/internal/model"
)

const changeCols = `counter, id, user_id, item_id, item_name, type, created_time`

func scanChange(row interface{ Scan(...any) error }) (*model.Change, error) {
	var c model.Change
	err := row.Scan(&c.Counter, &c.ID, &c.UserID, &c.ItemID, &c.ItemName, &c.Type, &c.CreatedTime)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

func (q *queries) InsertChange(ctx context.Context, ch *model.Change) error {
	_, err := q.db.ExecContext(ctx,
		`INSERT INTO changes (id, user_id, item_id, item_name, type, created_time)
		 VALUES (?,?,?,?,?,?)`,
		ch.ID, ch.UserID, ch.ItemID, ch.ItemName, ch.Type, ch.CreatedTime)
	return mapErr(err)
}

func (q *queries) ChangeByID(ctx context.Context, id string) (*model.Change, error) {
	return scanChange(q.db.QueryRowContext(ctx,
		`SELECT `+changeCols+` FROM changes WHERE id = ?`, id))
}

func (q *queries) ChangesAfter(ctx context.Context, userID string, afterCounter int64, limit int) ([]model.Change, error) {
	rows, err := q.db.QueryContext(ctx,
		`SELECT `+changeCols+` FROM changes WHERE user_id = ? AND counter > ?
		 ORDER BY counter LIMIT ?`, userID, afterCounter, limit)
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
// that have been superseded by any newer change for the same item. Create and
// delete rows are always kept so full resyncs stay correct.
func (q *queries) PruneSupersededChanges(ctx context.Context, before int64) (int64, error) {
	res, err := q.db.ExecContext(ctx,
		`DELETE FROM changes WHERE type = ? AND created_time < ?
		 AND EXISTS (SELECT 1 FROM changes c2
		             WHERE c2.item_id = changes.item_id AND c2.counter > changes.counter)`,
		model.ChangeUpdate, before)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
