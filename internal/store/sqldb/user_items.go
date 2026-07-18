package sqldb

import (
	"context"
	"database/sql"
	"errors"

	"curtisanalytical.com/noplin/internal/model"
)

var userItemCols = []string{"user_id", "item_id", "created_time", "updated_time"}
var userItemConflictCols = []string{"user_id", "item_id"}

// CreateUserItem grants userID access to itemID. It is idempotent: created is
// false when the row already existed (relied on for fan-out idempotency).
func (q *queries) CreateUserItem(ctx context.Context, userID, itemID string, now int64) (created bool, err error) {
	sqlStr := q.d.InsertIgnore("user_items", userItemCols, userItemConflictCols)
	res, err := q.exec(ctx, sqlStr, userID, itemID, now, now)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// DeleteUserItem revokes userID's access to itemID. deleted is false when
// there was no such row.
func (q *queries) DeleteUserItem(ctx context.Context, userID, itemID string) (deleted bool, err error) {
	res, err := q.exec(ctx, `DELETE FROM user_items WHERE user_id = ? AND item_id = ?`, userID, itemID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

func (q *queries) UserItemExists(ctx context.Context, userID, itemID string) (bool, error) {
	var one int
	err := q.queryRow(ctx,
		`SELECT 1 FROM user_items WHERE user_id = ? AND item_id = ? LIMIT 1`, userID, itemID).Scan(&one)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// UserIDsByItem returns every user currently linked to itemID (its audience).
func (q *queries) UserIDsByItem(ctx context.Context, itemID string) ([]string, error) {
	rows, err := q.query(ctx, `SELECT user_id FROM user_items WHERE item_id = ?`, itemID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// DeleteUserItemsByItem removes all access rows for an item (on hard delete).
func (q *queries) DeleteUserItemsByItem(ctx context.Context, itemID string) error {
	_, err := q.exec(ctx, `DELETE FROM user_items WHERE item_id = ?`, itemID)
	return err
}

// ItemMetasByShareAndUser returns metas of items in shareID that userID can
// currently see (used when a recipient leaves, to know what to remove and
// record deletes for).
func (q *queries) ItemMetasByShareAndUser(ctx context.Context, shareID, userID string) ([]model.Item, error) {
	return q.scanItems(ctx,
		`SELECT `+itemMetaColsT+` FROM items
		 JOIN user_items ui ON ui.item_id = items.id AND ui.user_id = ?
		 WHERE items.jop_share_id = ?`, userID, shareID)
}
