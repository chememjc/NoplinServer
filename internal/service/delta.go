package service

import (
	"context"
	"encoding/json"

	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/serial"
	"curtisanalytical.com/noplin/internal/store"
)

// Delta serves the change feed clients poll during sync.
type Delta struct {
	st           store.Store
	defaultLimit int
	maxLimit     int
	// withItems reports whether delta-with-items is enabled (nil = disabled).
	// When on, every page entry carries a jopItem key: clients detect the mode
	// from key PRESENCE on the first entry of each page and then consume
	// jopItem instead of fetching item contents individually.
	withItems func() bool
	// maxBytes bounds the serialized jopItem payload per page; on overrun the
	// raw window is truncated in memory (preserving cursor semantics) so the
	// client paginates. A single oversized item may still exceed it.
	maxBytes int64
}

func NewDelta(st store.Store, defaultLimit int) *Delta {
	return &Delta{st: st, defaultLimit: defaultLimit, maxLimit: 1000, maxBytes: 4 << 20}
}

// SetWithItems installs the runtime toggle for delta-with-items. fn is
// consulted per request; nil disables the feature.
func (d *Delta) SetWithItems(fn func() bool) { d.withItems = fn }

// SetMaxResponseBytes overrides the per-page jopItem byte budget.
func (d *Delta) SetMaxResponseBytes(n int64) {
	if n > 0 {
		d.maxBytes = n
	}
}

// DeltaItem is one entry of a delta page, shaped for the wire.
type DeltaItem struct {
	ID             string           `json:"id"`
	ItemID         string           `json:"item_id"`
	ItemName       string           `json:"item_name"`
	Type           model.ChangeType `json:"type"`
	UpdatedTime    int64            `json:"updated_time"`
	JopUpdatedTime int64            `json:"jop_updated_time,omitempty"`
	// JopItem is the parsed item content (the client's unserialize output as
	// JSON). Its PRESENCE is the wire switch: when delta-with-items is off it
	// must be nil so the key is omitted entirely (clients flip into
	// with-items mode on seeing the key); when on, every entry carries it —
	// an object for jop-typed create/update entries, JSON null for raw items
	// and deletes (clients check isDeleted before reading it).
	JopItem json.RawMessage `json:"jopItem,omitempty"`
}

type DeltaPage struct {
	Items   []DeltaItem `json:"items"`
	Cursor  string      `json:"cursor"`
	HasMore bool        `json:"has_more"`
}

// jsonNull is the explicit jopItem value for entries with no parsed content.
var jsonNull = json.RawMessage("null")

// Changes returns the next delta page after cursor. The response cursor is
// the id of the last RAW change row USED (before compression; a page may use
// a truncated prefix of the fetched window when the jopItem byte budget is
// hit), so pages never re-serve compressed-away rows. An unknown cursor means
// the change row was pruned or bogus: the client must resync.
func (d *Delta) Changes(ctx context.Context, userID, cursor string, limit int) (*DeltaPage, error) {
	if limit <= 0 {
		limit = d.defaultLimit
	}
	if limit > d.maxLimit {
		limit = d.maxLimit
	}

	q := d.st.Read()
	afterCounter := int64(0)
	if cursor != "" {
		ch, err := q.ChangeByID(ctx, cursor)
		if err != nil {
			return nil, err
		}
		if ch == nil || ch.UserID != userID {
			return nil, ErrResyncRequired
		}
		afterCounter = ch.Counter
	}

	raw, err := q.ChangesAfter(ctx, userID, afterCounter, limit)
	if err != nil {
		return nil, err
	}

	if d.withItems == nil || !d.withItems() {
		return d.buildPage(ctx, q, userID, raw, cursor, len(raw) >= limit)
	}
	return d.buildPageWithItems(ctx, q, userID, raw, cursor, limit)
}

// buildPage is the classic (no-jopItem) page: metadata-only reads, wire shape
// byte-identical to pre-delta-with-items servers.
func (d *Delta) buildPage(ctx context.Context, q store.Q, userID string, raw []model.Change, cursor string, hasMore bool) (*DeltaPage, error) {
	page := &DeltaPage{Items: []DeltaItem{}, Cursor: cursor, HasMore: hasMore}
	if len(raw) > 0 {
		page.Cursor = raw[len(raw)-1].ID
	}
	for _, ch := range compressChanges(raw) {
		di := DeltaItem{
			ID:          ch.ID,
			ItemID:      ch.ItemID,
			ItemName:    ch.ItemName,
			Type:        ch.Type,
			UpdatedTime: ch.CreatedTime,
		}
		if ch.Type != model.ChangeDelete {
			meta, err := q.ItemMetaByName(ctx, userID, ch.ItemName)
			if err != nil {
				return nil, err
			}
			if meta == nil {
				// Item already deleted; its delete row arrives on a later
				// page, so skip this stale create/update.
				continue
			}
			di.UpdatedTime = meta.UpdatedTime
			di.JopUpdatedTime = meta.JopUpdatedTime
		}
		page.Items = append(page.Items, di)
	}
	return page, nil
}

// deltaContent caches one item's content-bearing read and its serialized
// jopItem for the duration of a page build, so budget-truncation rebuilds
// never re-read or re-parse.
type deltaContent struct {
	item *model.Item // nil = missing (deleted between listing and read)
	jop  json.RawMessage
}

// buildPageWithItems builds a delta page with jopItem inlined on every entry.
// The raw window was fetched once; if the serialized jopItem payload exceeds
// the byte budget, the raw PREFIX is halved in memory and the page rebuilt
// from cache — the cursor is then the last raw row of the prefix actually
// used, exactly preserving the never-re-serve-compressed-rows guarantee. The
// floor is one raw row: a single oversized item ships anyway (the client
// would have downloaded it individually otherwise).
func (d *Delta) buildPageWithItems(ctx context.Context, q store.Q, userID string, raw []model.Change, cursor string, limit int) (*DeltaPage, error) {
	cache := map[string]*deltaContent{}
	prefix := len(raw)
	for {
		page := &DeltaPage{Items: []DeltaItem{}, Cursor: cursor}
		if prefix > 0 {
			page.Cursor = raw[prefix-1].ID
		}
		var size int64
		for _, ch := range compressChanges(raw[:prefix]) {
			di := DeltaItem{
				ID:          ch.ID,
				ItemID:      ch.ItemID,
				ItemName:    ch.ItemName,
				Type:        ch.Type,
				UpdatedTime: ch.CreatedTime,
				JopItem:     jsonNull,
			}
			if ch.Type != model.ChangeDelete {
				c, err := d.loadContent(ctx, q, userID, ch.ItemName, cache)
				if err != nil {
					return nil, err
				}
				if c.item == nil {
					continue // stale create/update; the delete row follows later
				}
				di.UpdatedTime = c.item.UpdatedTime
				di.JopUpdatedTime = c.item.JopUpdatedTime
				di.JopItem = c.jop
				size += int64(len(c.jop))
			}
			page.Items = append(page.Items, di)
		}
		truncated := prefix < len(raw)
		if size <= d.maxBytes || prefix <= 1 {
			page.HasMore = truncated || len(raw) >= limit
			return page, nil
		}
		prefix /= 2
		if prefix < 1 {
			prefix = 1
		}
	}
}

// loadContent reads an item (content-bearing) once per page and serializes
// its jopItem: the parsed Joplin item for jop-typed items, JSON null for raw
// blobs (e.g. ".resource/*", info.json) and for content that fails to parse.
func (d *Delta) loadContent(ctx context.Context, q store.Q, userID, name string, cache map[string]*deltaContent) (*deltaContent, error) {
	if c, ok := cache[name]; ok {
		return c, nil
	}
	it, err := q.ItemByName(ctx, userID, name)
	if err != nil {
		return nil, err
	}
	c := &deltaContent{item: it, jop: jsonNull}
	if it != nil && it.JopType > 0 {
		if obj, jerr := serial.BuildJopItem(it.Content); jerr == nil {
			if b, merr := json.Marshal(obj); merr == nil {
				c.jop = b
			}
		}
	}
	cache[name] = c
	return c, nil
}

// compressChanges merges each item's changes within the page:
// create+update=create, create+delete=delete, update+update=update,
// update+delete=delete, delete+create=create. The surviving entry keeps the
// most recent row's identity with the merged type, in that row's position.
//
// A share-id transition is a fence: if a change carries a different
// previous_share_id than the item's open slot, the slot is closed and a new
// one opened, so the client observes the item moving between share contexts
// rather than having those events collapsed away.
func compressChanges(raw []model.Change) []model.Change {
	type slot struct {
		ch model.Change
	}
	byItem := map[string]*slot{}
	order := []*slot{}
	for _, ch := range raw {
		prev, seen := byItem[ch.ItemID]
		if !seen || ch.PreviousShareID != prev.ch.PreviousShareID {
			s := &slot{ch: ch}
			byItem[ch.ItemID] = s
			order = append(order, s)
			continue
		}
		merged := mergeChangeType(prev.ch.Type, ch.Type)
		prev.ch = ch
		prev.ch.Type = merged
	}
	out := make([]model.Change, 0, len(order))
	for _, s := range order {
		out = append(out, s.ch)
	}
	return out
}

func mergeChangeType(prev, next model.ChangeType) model.ChangeType {
	switch {
	case prev == model.ChangeCreate && next == model.ChangeUpdate:
		return model.ChangeCreate
	case prev == model.ChangeCreate && next == model.ChangeDelete:
		return model.ChangeDelete
	case prev == model.ChangeUpdate && next == model.ChangeDelete:
		return model.ChangeDelete
	case prev == model.ChangeDelete && next == model.ChangeCreate:
		return model.ChangeCreate
	default:
		return next
	}
}
