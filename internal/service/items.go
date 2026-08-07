package service

import (
	"context"
	"fmt"
	"strings"
	"time"

	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/serial"
	"curtisanalytical.com/noplin/internal/store"
)

// Items is the single write path for sync objects. Every mutation records a
// change-log row in the same transaction, which is what makes edits made
// here (from the API, the web UI, or JEX import) visible to sync clients.
type Items struct {
	st store.Store
	// maxItemSize is the global per-item size cap in bytes (0 = unlimited).
	// A user's own MaxItemSize, when set, overrides it.
	maxItemSize int64
	now         func() int64
	// nudge, when set, is pinged after a mutation touching a shared item so
	// the reconciler runs promptly instead of waiting for its next tick.
	nudge chan<- struct{}
	// defaultQuota, when set, returns the global default per-user total-size
	// quota (bytes; 0 = unlimited) from runtime settings. A user's own
	// MaxTotalSize, when set, overrides it.
	defaultQuota func() int64
}

func NewItems(st store.Store, maxItemSize int64) *Items {
	return &Items{st: st, maxItemSize: maxItemSize, now: func() int64 { return time.Now().UnixMilli() }}
}

// SetDefaultQuota wires the global default total-size quota provider (typically
// backed by runtime settings). Owner-charged: a user's stored total is compared
// against their own MaxTotalSize, or this default when they have none.
func (s *Items) SetDefaultQuota(fn func() int64) { s.defaultQuota = fn }

// quotaFor returns the effective total-size quota (bytes; 0 = unlimited) for an
// owner: their per-user MaxTotalSize when set, else the global default.
func (s *Items) quotaFor(owner *model.User) int64 {
	if owner != nil && owner.MaxTotalSize > 0 {
		return owner.MaxTotalSize
	}
	if s.defaultQuota != nil {
		return s.defaultQuota()
	}
	return 0
}

// chargeQuota adjusts an owner's maintained total_size by delta inside the
// current write tx, rejecting a positive delta that would push the owner past
// their quota. A non-positive delta (unchanged or shrinking content) always
// applies — freeing or holding space is never blocked.
func (s *Items) chargeQuota(ctx context.Context, q store.Q, ownerID string, delta int64) error {
	if delta <= 0 {
		return q.AddUserTotalSize(ctx, ownerID, delta)
	}
	// The per-user override and the global default are the *limit*, which is
	// safe to read separately: it does not change under concurrent uploads.
	// The running total does, so the comparison against it must happen inside
	// the UPDATE — otherwise N parallel writes for one owner each read the
	// same pre-increment value and each conclude they fit.
	owner, err := q.UserByID(ctx, ownerID)
	if err != nil {
		return err
	}
	if owner == nil {
		// No row to charge. Preserve the previous no-op rather than reporting
		// a quota failure for what is really a dangling owner reference.
		return q.AddUserTotalSize(ctx, ownerID, delta)
	}
	limit := s.quotaFor(owner)
	if limit < 0 {
		// The SQL predicate treats 0 as unlimited; a negative ceiling would
		// make `total_size + delta <= limit` unsatisfiable and refuse every
		// write. Only the admin UI validates the setting, so normalize here.
		limit = 0
	}
	ok, err := q.ChargeUserTotalSize(ctx, ownerID, delta, limit)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: %d more bytes would exceed the %d byte quota", ErrQuotaExceeded, delta, limit)
	}
	return nil
}

// SetShareSyncNudge wires a non-blocking channel the reconciler drains; Save
// and Delete ping it after touching a shared item.
func (s *Items) SetShareSyncNudge(ch chan<- struct{}) { s.nudge = ch }

func (s *Items) notifyShareSync() {
	select {
	case s.nudge <- struct{}{}:
	default:
	}
}

func validateName(name string) error {
	switch {
	case name == "":
		return fmt.Errorf("%w: empty name", ErrMalformed)
	case len(name) > 512:
		return fmt.Errorf("%w: name too long", ErrMalformed)
	case strings.ContainsRune(name, 0):
		return fmt.Errorf("%w: name contains a null byte", ErrMalformed)
	case strings.HasPrefix(name, "/") || strings.Contains(name, ".."):
		return fmt.Errorf("%w: invalid name %q", ErrMalformed, name)
	}
	return nil
}

// Save stores content under name for user, creating or updating the item
// and recording the matching change row. shareID is the optional
// ?share_id= query value clients send for resource blobs.
func (s *Items) Save(ctx context.Context, user *model.User, name string, content []byte, shareID string) (*model.Item, error) {
	return s.save(ctx, user, name, content, shareID, false, 0)
}

// SaveIfUnchanged is Save with optimistic concurrency for read-modify-write
// callers: the write applies only if the stored item's UpdatedTime still
// equals expectedUpdatedTime (as read before building content); otherwise it
// returns ErrConflict so the caller can re-read and retry. A concurrent
// delete (item now missing) is also a conflict.
func (s *Items) SaveIfUnchanged(ctx context.Context, user *model.User, name string, content []byte, shareID string, expectedUpdatedTime int64) (*model.Item, error) {
	return s.save(ctx, user, name, content, shareID, true, expectedUpdatedTime)
}

func (s *Items) save(ctx context.Context, user *model.User, name string, content []byte, shareID string, cas bool, expectedUpdatedTime int64) (*model.Item, error) {
	if err := validateName(name); err != nil {
		return nil, err
	}
	// Create-path size budget uses the uploader (they become owner). Update
	// path re-checks against the item owner's MaxItemSize inside the tx so a
	// collaborator cannot grow a shared item past the owner's per-item cap.
	createLimit := s.maxItemSize
	if user.MaxItemSize > 0 {
		createLimit = user.MaxItemSize
	}

	it := &model.Item{
		UserID:      user.ID,
		Name:        name,
		Content:     content,
		ContentSize: int64(len(content)),
		JopShareID:  shareID,
	}
	if model.IsJoplinItemName(name) {
		fields, err := serial.ExtractFields(content)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrMalformed, err)
		}
		it.JopID = fields.ID
		it.JopParentID = fields.ParentID
		it.JopShareID = fields.ShareID
		it.JopType = fields.Type
		it.JopEncryptionApplied = fields.EncryptionApplied
		it.JopUpdatedTime = fields.UpdatedTime
	}

	now := s.now()
	var prevShareID string
	err := s.st.WriteTx(ctx, func(q store.Q) error {
		existing, err := q.ItemMetaByNameLocked(ctx, user.ID, name)
		if err != nil {
			return err
		}
		if existing != nil {
			prevShareID = existing.JopShareID
		}
		if cas {
			// Optimistic-concurrency check under the row lock: the item must
			// be exactly as the caller last read it.
			if existing == nil || existing.UpdatedTime != expectedUpdatedTime {
				return ErrConflict
			}
		}
		// Keep updated_time strictly monotonic per item: two writes within
		// the same millisecond would otherwise be indistinguishable to the
		// CAS check above (and to any updated_time-based caching).
		if existing != nil && now <= existing.UpdatedTime {
			now = existing.UpdatedTime + 1
		}
		if existing == nil {
			if createLimit > 0 && int64(len(content)) > createLimit {
				return fmt.Errorf("%w: %d bytes exceeds the %d byte limit", ErrTooLarge, len(content), createLimit)
			}
			// Create. The uploader owns the new item and gets an access row.
			// Uploading a shared item (share_id set) requires write permission
			// on that share.
			if it.JopShareID != "" {
				ok, err := s.canCreateInShare(ctx, q, user.ID, it.JopShareID)
				if err != nil {
					return err
				}
				if !ok {
					return ErrReadOnlyItem
				}
			}
			it.ID = model.NewID()
			it.CreatedTime = now
			it.UpdatedTime = now
			// Owner-charged quota: a newly created item is owned by the
			// uploader, so charge it against the uploader's total.
			if err := s.chargeQuota(ctx, q, user.ID, it.ContentSize); err != nil {
				return err
			}
			if err := q.CreateItem(ctx, it); err != nil {
				return err
			}
			if _, err := q.CreateUserItem(ctx, user.ID, it.ID, now); err != nil {
				return err
			}
			// Fan-out of access to other members is the reconciler's job; the
			// create itself is recorded for the uploader only.
			return recordChange(ctx, q, model.ChangeCreate, itemRef{ID: it.ID, Name: name}, []string{user.ID}, "", now)
		}

		// Update. Must have write permission on the (possibly shared) item.
		ok, err := canWriteItem(ctx, q, user.ID, existing)
		if err != nil {
			return err
		}
		if !ok {
			return ErrReadOnlyItem
		}
		// Size limit is the item owner's, not the editor's: storage and
		// quota are owner-charged.
		limit := s.maxItemSize
		if existing.UserID == user.ID {
			if user.MaxItemSize > 0 {
				limit = user.MaxItemSize
			}
		} else {
			owner, oerr := q.UserByID(ctx, existing.UserID)
			if oerr != nil {
				return oerr
			}
			if owner != nil && owner.MaxItemSize > 0 {
				limit = owner.MaxItemSize
			}
		}
		if limit > 0 && int64(len(content)) > limit {
			return fmt.Errorf("%w: %d bytes exceeds the %d byte limit", ErrTooLarge, len(content), limit)
		}
		// If this update moves the item into a DIFFERENT share, the caller must
		// be allowed to place items into that share — otherwise a read-only
		// member could re-upload one of their own items with a victim share's
		// id and have the reconciler fan it out to every member. This mirrors
		// the create-path check (canCreateInShare).
		if it.JopShareID != "" && it.JopShareID != existing.JopShareID {
			okShare, err := s.canCreateInShare(ctx, q, user.ID, it.JopShareID)
			if err != nil {
				return err
			}
			if !okShare {
				return ErrReadOnlyItem
			}
			// canCreateInShare says yes to anyone placing items into a share
			// they own, which is right on the create path (the uploader owns
			// what they upload) but not here: a write-capable recipient could
			// otherwise move the OWNER's item into their own share and fan it
			// out to third parties of their choosing. Re-parenting someone
			// else's item is only ever legitimate into a share the item's
			// owner controls.
			if existing.UserID != user.ID {
				target, err := q.ShareByID(ctx, it.JopShareID)
				if err != nil {
					return err
				}
				// Fail closed on an unknown share id too. canCreateInShare
				// tolerates a missing share on the CREATE path (imported or
				// stale references to the uploader's own content), but that
				// rationale does not carry over here: stamping SOMEONE ELSE's
				// item with a share id that resolves to nothing just yanks it
				// out of the owner's real share for every other member.
				if target == nil || target.OwnerID != existing.UserID {
					return ErrReadOnlyItem
				}
			}
		}
		prevShare := existing.JopShareID
		it.ID = existing.ID
		it.UserID = existing.UserID // ownership does not transfer on edit
		it.CreatedTime = existing.CreatedTime
		it.UpdatedTime = now
		// Owner-charged quota: the size delta is charged to the item's owner
		// (not the editor), matching Joplin's shared-item accounting.
		if err := s.chargeQuota(ctx, q, existing.UserID, it.ContentSize-existing.ContentSize); err != nil {
			return err
		}
		if err := q.UpdateItem(ctx, it); err != nil {
			return err
		}

		// Audience = members of the item's current share (or previous, if it
		// just left one) plus the owner. Unshared items fan out to the owner
		// only.
		audience, err := s.updateAudience(ctx, q, existing.UserID, it.JopShareID, prevShare)
		if err != nil {
			return err
		}
		return recordChange(ctx, q, model.ChangeUpdate, itemRef{ID: it.ID, Name: name}, audience, prevShare, now)
	})
	if err != nil {
		return nil, err
	}
	// Nudge on leaving a share too (prevShareID set, new id empty): the
	// reconciler must promptly revoke the old audience's access rows, not
	// wait for the next tick.
	if s.nudge != nil && (it.JopShareID != "" || prevShareID != "") {
		s.notifyShareSync()
	}
	return it, nil
}

// canCreateInShare reports whether userID may create an item carrying shareID.
// If no server share matches the id (imported data, stale references, the
// owner's own pre-share content), the item is stored verbatim and the
// reconciler resolves access — only a non-owner injecting into an existing
// share must hold write permission.
func (s *Items) canCreateInShare(ctx context.Context, q store.Q, userID, shareID string) (bool, error) {
	share, err := q.ShareByID(ctx, shareID)
	if err != nil {
		return false, err
	}
	if share == nil {
		return true, nil
	}
	// Only folder shares are collaborative containers items may carry the id
	// of. The type check precedes the owner short-circuit deliberately: a note
	// stamped with a publish (type 1) or web-only note-user (type 100) share
	// id must be refused even from its OWNER, because such an id is never
	// listed by GET /api/shares — a Joplin client that received it would treat
	// the item as an orphaned share and delete it locally AND remotely. No
	// legitimate path stamps a non-folder id (publishing and note-sharing
	// never write jop_share_id), so this only rejects malformed/hostile input.
	if share.Type != model.ShareFolder {
		return false, nil
	}
	if share.OwnerID == userID {
		return true, nil
	}
	su, err := q.ShareUserByShareAndUser(ctx, shareID, userID)
	if err != nil {
		return false, err
	}
	return su != nil && su.Status == model.ShareAccepted && su.CanWrite, nil
}

// updateAudience computes the recipients of an item-update change.
func (s *Items) updateAudience(ctx context.Context, q store.Q, ownerID, shareID, prevShareID string) ([]string, error) {
	switch {
	case shareID != "":
		return audienceForShare(ctx, q, shareID, ownerID)
	case prevShareID != "":
		// Item just left a share: everyone who still sees it gets the update
		// before their access-delete arrives from the reconciler.
		return audienceForShare(ctx, q, prevShareID, ownerID)
	default:
		return []string{ownerID}, nil
	}
}

// Delete removes name for user. Deleting a missing item is a no-op, per the
// sync protocol. A deleter with write access removes the item for everyone who
// can see it (its audience), matching Joplin's shared-folder delete semantics.
func (s *Items) Delete(ctx context.Context, userID, name string) error {
	now := s.now()
	var touchedShare bool
	err := s.st.WriteTx(ctx, func(q store.Q) error {
		existing, err := q.ItemMetaByNameLocked(ctx, userID, name)
		if err != nil {
			return err
		}
		if existing == nil {
			return nil
		}
		ok, err := canWriteItem(ctx, q, userID, existing)
		if err != nil {
			return err
		}
		if !ok {
			return ErrReadOnlyItem
		}
		audience, err := q.UserIDsByItem(ctx, existing.ID)
		if err != nil {
			return err
		}
		if err := q.DeleteItemByID(ctx, existing.ID); err != nil {
			return err
		}
		// Tear down publish (type 1) and web-only note-user (type 100) shares
		// over this item, plus any anonymous-edit backup: a deleted note must
		// not leave a live public/shared link — or a retained copy of its
		// last body — behind. This also revokes a recipient-created publish
		// link when the note's owner deletes the note. Folder shares (type 3)
		// are intentionally left to DeleteShare/the reconciler, which also
		// revoke user_items and clear stamps.
		if shares, err := q.SharesByItemID(ctx, existing.ID); err != nil {
			return err
		} else {
			for i := range shares {
				if shares[i].Type != model.ShareNote && shares[i].Type != model.ShareNoteUser {
					continue
				}
				if err := q.ShareEditBackupDelete(ctx, shares[i].ID); err != nil {
					return err
				}
				// Note-user shares carry membership rows (but no user_items);
				// drop them so none dangle past the share.
				if shares[i].Type == model.ShareNoteUser {
					members, err := q.ShareUsersByShare(ctx, shares[i].ID)
					if err != nil {
						return err
					}
					for j := range members {
						if err := q.DeleteShareUser(ctx, members[j].ID); err != nil {
							return err
						}
					}
				}
				if err := q.DeleteShare(ctx, shares[i].ID); err != nil {
					return err
				}
			}
		}
		// Free the owner's charged bytes.
		if err := q.AddUserTotalSize(ctx, existing.UserID, -existing.ContentSize); err != nil {
			return err
		}
		if err := q.DeleteUserItemsByItem(ctx, existing.ID); err != nil {
			return err
		}
		touchedShare = existing.JopShareID != ""
		return recordChange(ctx, q, model.ChangeDelete, itemRef{ID: existing.ID, Name: name}, audience, existing.JopShareID, now)
	})
	if err == nil && s.nudge != nil && touchedShare {
		s.notifyShareSync()
	}
	return err
}
