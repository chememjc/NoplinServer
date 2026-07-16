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
}

func NewItems(st store.Store, maxItemSize int64) *Items {
	return &Items{st: st, maxItemSize: maxItemSize, now: func() int64 { return time.Now().UnixMilli() }}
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
	if err := validateName(name); err != nil {
		return nil, err
	}
	limit := s.maxItemSize
	if user.MaxItemSize > 0 {
		limit = user.MaxItemSize
	}
	if limit > 0 && int64(len(content)) > limit {
		return nil, fmt.Errorf("%w: %d bytes exceeds the %d byte limit", ErrTooLarge, len(content), limit)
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
	err := s.st.WriteTx(ctx, func(q store.Q) error {
		existing, err := q.ItemMetaByName(ctx, user.ID, name)
		if err != nil {
			return err
		}
		changeType := model.ChangeUpdate
		if existing == nil {
			changeType = model.ChangeCreate
			it.ID = model.NewID()
			it.CreatedTime = now
			it.UpdatedTime = now
			if err := q.CreateItem(ctx, it); err != nil {
				return err
			}
		} else {
			it.ID = existing.ID
			it.CreatedTime = existing.CreatedTime
			it.UpdatedTime = now
			if err := q.UpdateItem(ctx, it); err != nil {
				return err
			}
		}
		return q.InsertChange(ctx, &model.Change{
			ID:          model.NewID(),
			UserID:      user.ID,
			ItemID:      it.ID,
			ItemName:    name,
			Type:        changeType,
			CreatedTime: now,
		})
	})
	if err != nil {
		return nil, err
	}
	return it, nil
}

// Delete removes name for user. Deleting a missing item is a no-op, per the
// sync protocol.
func (s *Items) Delete(ctx context.Context, userID, name string) error {
	now := s.now()
	return s.st.WriteTx(ctx, func(q store.Q) error {
		existing, err := q.ItemMetaByName(ctx, userID, name)
		if err != nil {
			return err
		}
		if existing == nil {
			return nil
		}
		if err := q.DeleteItem(ctx, userID, name); err != nil {
			return err
		}
		return q.InsertChange(ctx, &model.Change{
			ID:          model.NewID(),
			UserID:      userID,
			ItemID:      existing.ID,
			ItemName:    name,
			Type:        model.ChangeDelete,
			CreatedTime: now,
		})
	})
}
