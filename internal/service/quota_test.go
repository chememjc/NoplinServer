package service

import (
	"context"
	"errors"
	"strings"
	"testing"

	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/store"
)

// reload fetches a fresh user row so tests can assert on the maintained
// total_size column.
func reloadUser(t *testing.T, st store.Store, id string) *model.User {
	t.Helper()
	u, err := st.Read().UserByID(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func TestQuotaOwnerChargedAndFreed(t *testing.T) {
	st := itemsTestStore(t)
	ctx := context.Background()
	items := NewItems(st, 0)

	u := itemsTestUser(t, st, 0)
	// Give the user a 1000-byte total quota.
	u.MaxTotalSize = 1000
	if err := st.WriteTx(ctx, func(q store.Q) error { return q.UpdateUser(ctx, u) }); err != nil {
		t.Fatal(err)
	}

	body := []byte(strings.Repeat("a", 400))
	if _, err := items.Save(ctx, u, "a.bin", body, ""); err != nil {
		t.Fatalf("first save under quota: %v", err)
	}
	if got := reloadUser(t, st, u.ID).TotalSize; got != 400 {
		t.Fatalf("total_size after create = %d, want 400", got)
	}

	// Second item brings usage to 800; still under 1000.
	if _, err := items.Save(ctx, u, "b.bin", body, ""); err != nil {
		t.Fatalf("second save under quota: %v", err)
	}

	// Third item would reach 1200 > 1000 → rejected.
	u = reloadUser(t, st, u.ID)
	if _, err := items.Save(ctx, u, "c.bin", body, ""); !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("over-quota save should return ErrQuotaExceeded, got %v", err)
	}
	if got := reloadUser(t, st, u.ID).TotalSize; got != 800 {
		t.Fatalf("rejected save must not change usage; total_size = %d, want 800", got)
	}

	// Deleting frees space, letting the third item back in.
	if err := items.Delete(ctx, u.ID, "a.bin"); err != nil {
		t.Fatal(err)
	}
	if got := reloadUser(t, st, u.ID).TotalSize; got != 400 {
		t.Fatalf("total_size after delete = %d, want 400", got)
	}
	u = reloadUser(t, st, u.ID)
	if _, err := items.Save(ctx, u, "c.bin", body, ""); err != nil {
		t.Fatalf("save after freeing space should succeed: %v", err)
	}
}

func TestQuotaUpdateDelta(t *testing.T) {
	st := itemsTestStore(t)
	ctx := context.Background()
	items := NewItems(st, 0)
	u := itemsTestUser(t, st, 0)

	if _, err := items.Save(ctx, u, "n.bin", []byte(strings.Repeat("x", 100)), ""); err != nil {
		t.Fatal(err)
	}
	if got := reloadUser(t, st, u.ID).TotalSize; got != 100 {
		t.Fatalf("total_size = %d, want 100", got)
	}
	// Growing the item adjusts usage by the delta.
	if _, err := items.Save(ctx, u, "n.bin", []byte(strings.Repeat("x", 250)), ""); err != nil {
		t.Fatal(err)
	}
	if got := reloadUser(t, st, u.ID).TotalSize; got != 250 {
		t.Fatalf("total_size after grow = %d, want 250", got)
	}
	// Shrinking too.
	if _, err := items.Save(ctx, u, "n.bin", []byte("x"), ""); err != nil {
		t.Fatal(err)
	}
	if got := reloadUser(t, st, u.ID).TotalSize; got != 1 {
		t.Fatalf("total_size after shrink = %d, want 1", got)
	}
}

func TestQuotaGlobalDefaultProvider(t *testing.T) {
	st := itemsTestStore(t)
	ctx := context.Background()
	items := NewItems(st, 0)
	// Global default quota of 100 bytes via the provider; user has no per-user
	// quota, so the default applies.
	items.SetDefaultQuota(func() int64 { return 100 })
	u := itemsTestUser(t, st, 0)

	if _, err := items.Save(ctx, u, "a.bin", []byte(strings.Repeat("z", 80)), ""); err != nil {
		t.Fatalf("save under global default: %v", err)
	}
	u = reloadUser(t, st, u.ID)
	if _, err := items.Save(ctx, u, "b.bin", []byte(strings.Repeat("z", 80)), ""); !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("over global-default quota should be rejected, got %v", err)
	}
}

// TestQuotaOwnerChargedNotEditor verifies a shared item's size is charged to
// its owner, not to the recipient who edits it.
func TestQuotaOwnerChargedNotEditor(t *testing.T) {
	st := itemsTestStore(t)
	ctx := context.Background()
	items := NewItems(st, 0)

	owner := itemsTestUser(t, st, 0)
	editor := itemsTestUser(t, st, 0)

	// Craft a shared item owned by `owner`, granting `editor` write access via
	// an accepted share membership plus an access row.
	shareID := model.NewID()
	name := model.NewID() // arbitrary; write path treats non-Joplin names verbatim
	it := makeItem(t, st, owner, name, "", shareID, model.JopNote, "")
	mustWriteSvc(t, st, func(q store.Q) error {
		if err := q.CreateShare(ctx, &model.Share{ID: shareID, OwnerID: owner.ID, ItemID: it.ID,
			Type: model.ShareFolder, CreatedTime: 1, UpdatedTime: 1}); err != nil {
			return err
		}
		if err := q.CreateShareUser(ctx, &model.ShareUser{ID: model.NewID(), ShareID: shareID,
			UserID: editor.ID, Status: model.ShareAccepted, CanWrite: true, CreatedTime: 1, UpdatedTime: 1}); err != nil {
			return err
		}
		_, err := q.CreateUserItem(ctx, editor.ID, it.ID, 1)
		return err
	})

	// The editor updates the shared item; the size delta lands on the owner.
	body := []byte(strings.Repeat("z", 500))
	if _, err := items.Save(ctx, editor, name, body, shareID); err != nil {
		t.Fatalf("editor write to shared item: %v", err)
	}
	if got := reloadUser(t, st, owner.ID).TotalSize; got != int64(len(body))-it.ContentSize {
		t.Fatalf("owner should be charged the delta (%d), got %d", int64(len(body))-it.ContentSize, got)
	}
	if got := reloadUser(t, st, editor.ID).TotalSize; got != 0 {
		t.Fatalf("editor must not be charged, got %d", got)
	}
}
