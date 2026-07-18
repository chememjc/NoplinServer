package service

import (
	"context"
	"errors"

	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/store"
)

// ErrReadOnlyItem is returned when a user may see an item (via a share) but is
// not permitted to modify it. The API maps it to HTTP 403 code "isReadOnly".
var ErrReadOnlyItem = errors.New("service: item is read-only for this user")

// canWriteItem reports whether requesterID may mutate an item they can already
// see. It is the single write-authorization decision for the fan-out model:
//
//   - the item owner may always write;
//   - an item with no share id, owned by someone else, is not writable
//     (a visible-but-unshared anomaly: fail closed);
//   - a share member may write iff they accepted and hold can_write.
//
// requesterID having read access (a user_items row) is assumed — callers
// resolve the item through an access-scoped read first.
func canWriteItem(ctx context.Context, q store.Q, requesterID string, it *model.Item) (bool, error) {
	if it.UserID == requesterID {
		return true, nil
	}
	if it.JopShareID == "" {
		return false, nil
	}
	share, err := q.ShareByID(ctx, it.JopShareID)
	if err != nil {
		return false, err
	}
	if share == nil {
		return false, nil
	}
	if share.OwnerID == requesterID {
		return true, nil
	}
	su, err := q.ShareUserByShareAndUser(ctx, share.ID, requesterID)
	if err != nil {
		return false, err
	}
	if su == nil || su.Status != model.ShareAccepted {
		return false, nil
	}
	return su.CanWrite, nil
}
