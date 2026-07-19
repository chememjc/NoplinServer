package sqldb

import (
	"context"
	"database/sql"
	"errors"

	"curtisanalytical.com/noplin/internal/model"
)

const itemCols = `id, user_id, name, content, content_size, jop_id, jop_parent_id,
	jop_share_id, jop_type, jop_encryption_applied, jop_updated_time, created_time, updated_time`

// itemMetaCols selects a zero-length blob in place of content so Item scans
// uniformly while metadata queries skip loading blobs. The %EMPTYBLOB%
// sentinel is rendered per dialect during rebind.
const itemMetaCols = `id, user_id, name, %EMPTYBLOB% AS content, content_size, jop_id, jop_parent_id,
	jop_share_id, jop_type, jop_encryption_applied, jop_updated_time, created_time, updated_time`

// itemColsT / itemMetaColsT are the same column lists qualified with items.*
// for queries that join user_items (where an unqualified user_id would be
// ambiguous).
const itemColsT = `items.id, items.user_id, items.name, items.content, items.content_size, items.jop_id, items.jop_parent_id,
	items.jop_share_id, items.jop_type, items.jop_encryption_applied, items.jop_updated_time, items.created_time, items.updated_time`
const itemMetaColsT = `items.id, items.user_id, items.name, %EMPTYBLOB% AS content, items.content_size, items.jop_id, items.jop_parent_id,
	items.jop_share_id, items.jop_type, items.jop_encryption_applied, items.jop_updated_time, items.created_time, items.updated_time`

func scanItem(row interface{ Scan(...any) error }) (*model.Item, error) {
	var it model.Item
	err := row.Scan(&it.ID, &it.UserID, &it.Name, &it.Content, &it.ContentSize,
		&it.JopID, &it.JopParentID, &it.JopShareID, &it.JopType,
		&it.JopEncryptionApplied, &it.JopUpdatedTime, &it.CreatedTime, &it.UpdatedTime)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &it, nil
}

func (q *queries) scanItems(ctx context.Context, query string, args ...any) ([]model.Item, error) {
	rows, err := q.query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Item
	for rows.Next() {
		it, err := scanItem(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *it)
	}
	return out, rows.Err()
}

// Item reads are access-scoped through user_items: a user sees an item iff a
// user_items row links them to it (they own it, or a share granted access).
// The item's own columns are qualified with items.* to disambiguate from the
// join table. Names/jop_ids are effectively unique across the rows a single
// user can see (a shared item is one row the recipient links to, not a copy),
// so the single-row lookups return at most one row; LIMIT 1 keeps that
// guaranteed.
const itemJoin = ` FROM items JOIN user_items ui ON ui.item_id = items.id AND ui.user_id = ?`

func (q *queries) ItemByName(ctx context.Context, userID, name string) (*model.Item, error) {
	return scanItem(q.queryRow(ctx,
		`SELECT `+itemColsT+itemJoin+` WHERE items.name = ? LIMIT 1`, userID, name))
}

func (q *queries) ItemMetaByName(ctx context.Context, userID, name string) (*model.Item, error) {
	return scanItem(q.queryRow(ctx,
		`SELECT `+itemMetaColsT+itemJoin+` WHERE items.name = ? LIMIT 1`, userID, name))
}

// ItemMetaByNameLocked is ItemMetaByName with a row lock (FOR UPDATE on
// servers, no-op on SQLite) for read-modify-write inside a WriteTx.
func (q *queries) ItemMetaByNameLocked(ctx context.Context, userID, name string) (*model.Item, error) {
	return scanItem(q.queryRow(ctx,
		`SELECT `+itemMetaColsT+itemJoin+` WHERE items.name = ? LIMIT 1`+q.d.ForUpdate(), userID, name))
}

// ItemMetaByID fetches an item by its server id with no access scoping. Used
// by the reconciler, which operates across all users.
func (q *queries) ItemMetaByID(ctx context.Context, id string) (*model.Item, error) {
	return scanItem(q.queryRow(ctx,
		`SELECT `+itemMetaCols+` FROM items WHERE id = ?`, id))
}

func (q *queries) CreateItem(ctx context.Context, it *model.Item) error {
	_, err := q.exec(ctx,
		`INSERT INTO items (`+itemCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		it.ID, it.UserID, it.Name, it.Content, it.ContentSize, it.JopID, it.JopParentID,
		it.JopShareID, it.JopType, it.JopEncryptionApplied, it.JopUpdatedTime,
		it.CreatedTime, it.UpdatedTime)
	return q.mapErr(err)
}

// UpdateItem updates by server id, not by owner, so a share writer who is not
// the owner can update a shared item.
func (q *queries) UpdateItem(ctx context.Context, it *model.Item) error {
	_, err := q.exec(ctx,
		`UPDATE items SET content=?, content_size=?, jop_id=?, jop_parent_id=?, jop_share_id=?,
		 jop_type=?, jop_encryption_applied=?, jop_updated_time=?, updated_time=?
		 WHERE id=?`,
		it.Content, it.ContentSize, it.JopID, it.JopParentID, it.JopShareID,
		it.JopType, it.JopEncryptionApplied, it.JopUpdatedTime, it.UpdatedTime,
		it.ID)
	return q.mapErr(err)
}

// DeleteItemByID hard-deletes an item row. Callers also delete its user_items
// rows and record the fan-out delete changes.
func (q *queries) DeleteItemByID(ctx context.Context, id string) error {
	_, err := q.exec(ctx, `DELETE FROM items WHERE id = ?`, id)
	return err
}

func (q *queries) ItemMetasByPrefix(ctx context.Context, userID, prefix string, limit, offset int) ([]model.Item, error) {
	// ESCAPE so literal % and _ in names cannot widen the match. The escape
	// character is '!' (not '\') because on MySQL a backslash is already the
	// string-literal escape unless NO_BACKSLASH_ESCAPES is set; '!' is
	// portable verbatim across SQLite, PostgreSQL and MySQL.
	pattern := escapeLike(prefix) + "%"
	return q.scanItems(ctx,
		`SELECT `+itemMetaColsT+itemJoin+` WHERE items.name LIKE ? ESCAPE '!'
		 ORDER BY items.name LIMIT ? OFFSET ?`, userID, pattern, limit, offset)
}

func (q *queries) ItemMetasByJopType(ctx context.Context, userID string, jopType int) ([]model.Item, error) {
	return q.scanItems(ctx,
		`SELECT `+itemMetaColsT+itemJoin+` WHERE items.jop_type = ? ORDER BY items.name`,
		userID, jopType)
}

// ItemMetasByJopParent returns metas of the items directly parented at
// parentJopID, access-scoped through user_items. Used by the subtree walk that
// backs scoped JEX export.
func (q *queries) ItemMetasByJopParent(ctx context.Context, userID, parentJopID string) ([]model.Item, error) {
	return q.scanItems(ctx,
		`SELECT `+itemMetaColsT+itemJoin+` WHERE items.jop_parent_id = ? ORDER BY items.name`,
		userID, parentJopID)
}

func (q *queries) ItemByJopID(ctx context.Context, userID, jopID string) (*model.Item, error) {
	return scanItem(q.queryRow(ctx,
		`SELECT `+itemColsT+itemJoin+` WHERE items.jop_id = ? LIMIT 1`, userID, jopID))
}

func (q *queries) ListItemMetas(ctx context.Context, userID string) ([]model.Item, error) {
	return q.scanItems(ctx,
		`SELECT `+itemMetaColsT+itemJoin+` ORDER BY items.name`, userID)
}

// ItemMetasByShareID returns metas of all items carrying the given share id,
// across owners (used to grant access on share-accept and to reconcile).
func (q *queries) ItemMetasByShareID(ctx context.Context, shareID string) ([]model.Item, error) {
	return q.scanItems(ctx,
		`SELECT `+itemMetaCols+` FROM items WHERE jop_share_id = ? ORDER BY name`, shareID)
}

// ItemContentByOwnerName returns the content blob of the item named `name`
// owned by ownerID, with no access scoping. Returns (nil, nil) when absent.
func (q *queries) ItemContentByOwnerName(ctx context.Context, ownerID, name string) ([]byte, error) {
	var content []byte
	err := q.queryRow(ctx,
		`SELECT content FROM items WHERE user_id = ? AND name = ? LIMIT 1`, ownerID, name).Scan(&content)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return content, nil
}

func escapeLike(s string) string {
	var out []byte
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '%', '_', '!':
			out = append(out, '!')
		}
		out = append(out, s[i])
	}
	return string(out)
}
