package service

import (
	"context"

	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/store"
)

// Delta serves the change feed clients poll during sync.
type Delta struct {
	st           store.Store
	defaultLimit int
	maxLimit     int
}

func NewDelta(st store.Store, defaultLimit int) *Delta {
	return &Delta{st: st, defaultLimit: defaultLimit, maxLimit: 1000}
}

// DeltaItem is one entry of a delta page, shaped for the wire.
type DeltaItem struct {
	ID             string           `json:"id"`
	ItemID         string           `json:"item_id"`
	ItemName       string           `json:"item_name"`
	Type           model.ChangeType `json:"type"`
	UpdatedTime    int64            `json:"updated_time"`
	JopUpdatedTime int64            `json:"jop_updated_time,omitempty"`
	// jopItem is deliberately never included: its presence would make
	// clients treat the server as delta-with-items capable and skip
	// content downloads.
}

type DeltaPage struct {
	Items   []DeltaItem `json:"items"`
	Cursor  string      `json:"cursor"`
	HasMore bool        `json:"has_more"`
}

// Changes returns the next delta page after cursor. The response cursor is
// the id of the last RAW change row fetched (before compression), so pages
// never re-serve compressed-away rows. An unknown cursor means the change
// row was pruned or bogus: the client must resync.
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

	page := &DeltaPage{Items: []DeltaItem{}, Cursor: cursor, HasMore: len(raw) >= limit}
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

// compressChanges merges each item's changes within the page:
// create+update=create, create+delete=delete, update+update=update,
// update+delete=delete, delete+create=create. The surviving entry keeps the
// most recent row's identity with the merged type, in that row's position.
func compressChanges(raw []model.Change) []model.Change {
	type slot struct {
		idx int
		ch  model.Change
	}
	byItem := map[string]*slot{}
	order := []*slot{}
	for _, ch := range raw {
		prev, seen := byItem[ch.ItemID]
		if !seen {
			s := &slot{idx: len(order), ch: ch}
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
