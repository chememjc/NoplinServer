package service

import (
	"context"

	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/store"
)

// itemRef identifies the item a change concerns.
type itemRef struct {
	ID   string
	Name string
}

// recordChange writes the change-log rows for one item mutation, always inside
// the caller's WriteTx.
//
//   - ChangeUpdate fans out one row per audience user (accepted share members +
//     owner when shared, else the owner alone). All rows share created_time so
//     delta compression groups them, and carry previousShareID.
//   - ChangeCreate / ChangeDelete are access events: exactly one row for the
//     user whose user_items row was added or removed.
func recordChange(ctx context.Context, q store.Q, typ model.ChangeType, item itemRef, userIDs []string, previousShareID string, now int64) error {
	if len(userIDs) == 0 {
		return nil
	}
	if len(userIDs) == 1 {
		return q.InsertChange(ctx, &model.Change{
			ID: model.NewID(), UserID: userIDs[0], ItemID: item.ID, ItemName: item.Name,
			Type: typ, PreviousShareID: previousShareID, CreatedTime: now,
		})
	}
	chs := make([]model.Change, 0, len(userIDs))
	for _, uid := range userIDs {
		chs = append(chs, model.Change{
			ID: model.NewID(), UserID: uid, ItemID: item.ID, ItemName: item.Name,
			Type: typ, PreviousShareID: previousShareID, CreatedTime: now,
		})
	}
	return q.InsertChanges(ctx, chs)
}

// audienceForShare returns the accepted members of shareID plus the share
// owner and the item owner, de-duplicated — the users who must receive an
// update to a shared item.
func audienceForShare(ctx context.Context, q store.Q, shareID, itemOwnerID string) ([]string, error) {
	accepted, err := q.AcceptedShareUserIDs(ctx, shareID)
	if err != nil {
		return nil, err
	}
	share, err := q.ShareByID(ctx, shareID)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []string
	add := func(id string) {
		if id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	add(itemOwnerID)
	// Only folder shares fan changes out to members. Anything else stamped
	// into an item (a publish link id, a web-only note-user share id — which
	// must NEVER reach sync clients) keeps an owner-only audience.
	if share != nil && share.Type == model.ShareFolder {
		add(share.OwnerID)
		for _, id := range accepted {
			add(id)
		}
	}
	return out, nil
}
