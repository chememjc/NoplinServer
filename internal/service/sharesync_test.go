package service

import (
	"context"
	"testing"

	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/store"
)

func mustWriteSvc(t *testing.T, st store.Store, fn func(store.Q) error) {
	t.Helper()
	if err := st.WriteTx(context.Background(), fn); err != nil {
		t.Fatal(err)
	}
}

// makeItem inserts an item owned by owner (with an owner access row) carrying
// the given jop fields, bypassing the write path so tests can craft any state.
func makeItem(t *testing.T, st store.Store, owner *model.User, name, jopID, shareID string, jopType int, parentID string) *model.Item {
	t.Helper()
	ctx := context.Background()
	it := &model.Item{
		ID: model.NewID(), UserID: owner.ID, Name: name, Content: []byte("body"), ContentSize: 4,
		JopID: jopID, JopParentID: parentID, JopShareID: shareID, JopType: jopType,
		CreatedTime: 1, UpdatedTime: 1,
	}
	mustWriteSvc(t, st, func(q store.Q) error {
		if err := q.CreateItem(ctx, it); err != nil {
			return err
		}
		_, err := q.CreateUserItem(ctx, owner.ID, it.ID, 1)
		return err
	})
	return it
}

func setItemShareID(t *testing.T, st store.Store, it *model.Item, shareID string) {
	t.Helper()
	it.JopShareID = shareID
	it.UpdatedTime++
	mustWriteSvc(t, st, func(q store.Q) error { return q.UpdateItem(context.Background(), it) })
}

func hasUserItem(t *testing.T, st store.Store, userID, itemID string) bool {
	t.Helper()
	ok, err := st.Read().UserItemExists(context.Background(), userID, itemID)
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

func countChanges(t *testing.T, st store.Store) int {
	t.Helper()
	chs, err := st.Read().ChangesAfterGlobal(context.Background(), 0, 1_000_000)
	if err != nil {
		t.Fatal(err)
	}
	return len(chs)
}

func countChangesForUser(t *testing.T, st store.Store, userID string, typ model.ChangeType) int {
	t.Helper()
	chs, err := st.Read().ChangesAfterGlobal(context.Background(), 0, 1_000_000)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for i := range chs {
		if chs[i].UserID == userID && chs[i].Type == typ {
			n++
		}
	}
	return n
}

// runToFixedPoint drives RunOnce until the reconciler's own emitted changes
// stop producing new work (convergence), proving no infinite loop.
func runToFixedPoint(t *testing.T, st store.Store, rs *ShareSync) {
	t.Helper()
	ctx := context.Background()
	prev := -1
	for i := 0; i < 20; i++ {
		if err := rs.RunOnce(ctx); err != nil {
			t.Fatal(err)
		}
		n := countChanges(t, st)
		if n == prev {
			return
		}
		prev = n
	}
	t.Fatalf("reconciler did not converge after 20 passes")
}

// acceptedFolderShare builds a folder share owned by owner with `recipient`
// accepted and CanWrite, plus `noteJopIDs` notes carrying the share id, and the
// folder item itself carrying the share id. Returns the share.
func acceptedFolderShare(t *testing.T, st store.Store, owner, recipient *model.User, canWrite bool, notes ...string) (*model.Share, []*model.Item) {
	t.Helper()
	ctx := context.Background()
	shares := NewShares(st)
	folder := makeItem(t, st, owner, "folder", "folderjop", "", model.JopFolder, "")
	share, err := shares.CreateFolderShare(ctx, owner, "folderjop", "")
	if err != nil {
		t.Fatal(err)
	}
	setItemShareID(t, st, folder, share.ID)
	items := []*model.Item{folder}
	for i, n := range notes {
		it := makeItem(t, st, owner, n, "notejop"+n, share.ID, model.JopNote, "folderjop")
		_ = i
		items = append(items, it)
	}
	su, err := shares.AddRecipient(ctx, owner, share.ID, recipient.Email, canWrite, "mk")
	if err != nil {
		t.Fatal(err)
	}
	if err := shares.Respond(ctx, recipient, su.ID, true); err != nil {
		t.Fatal(err)
	}
	return share, items
}

func TestShareRespondFansOutAccess(t *testing.T) {
	st := itemsTestStore(t)
	owner := itemsTestUser(t, st, 0)
	recipient := itemsTestUser(t, st, 0)

	_, items := acceptedFolderShare(t, st, owner, recipient, true, "n1", "n2")

	// Recipient now has an access row for every item in the share.
	for _, it := range items {
		if !hasUserItem(t, st, recipient.ID, it.ID) {
			t.Fatalf("recipient missing user_item for %s", it.Name)
		}
	}
	// And a create change per granted item.
	if got := countChangesForUser(t, st, recipient.ID, model.ChangeCreate); got != len(items) {
		t.Fatalf("recipient create changes = %d, want %d", got, len(items))
	}
	// The recipient can now see the shared notes by jop type.
	notes, err := st.Read().ItemMetasByJopType(context.Background(), recipient.ID, model.JopNote)
	if err != nil {
		t.Fatal(err)
	}
	if len(notes) != 2 {
		t.Fatalf("recipient sees %d notes, want 2", len(notes))
	}
}

func TestSharedItemReadOnlyEnforcement(t *testing.T) {
	st := itemsTestStore(t)
	ctx := context.Background()
	owner := itemsTestUser(t, st, 0)
	ro := itemsTestUser(t, st, 0)
	rw := itemsTestUser(t, st, 0)

	share, _ := acceptedFolderShare(t, st, owner, ro, false, "n1")
	// Add a second, writable recipient to the same share.
	shares := NewShares(st)
	su, err := shares.AddRecipient(ctx, owner, share.ID, rw.Email, true, "mk")
	if err != nil {
		t.Fatal(err)
	}
	if err := shares.Respond(ctx, rw, su.ID, true); err != nil {
		t.Fatal(err)
	}

	items := NewItems(st, 0)
	// Read-only recipient cannot modify a shared item.
	if _, err := items.Save(ctx, ro, "n1", []byte("edit"), share.ID); err != ErrReadOnlyItem {
		t.Fatalf("read-only save err = %v, want ErrReadOnlyItem", err)
	}
	// Writable recipient can, and the update fans out to every audience member.
	if _, err := items.Save(ctx, rw, "n1", []byte("edit"), share.ID); err != nil {
		t.Fatalf("writable save failed: %v", err)
	}
	for _, u := range []*model.User{owner, ro, rw} {
		if countChangesForUser(t, st, u.ID, model.ChangeUpdate) == 0 {
			t.Fatalf("no update change fanned out to %s", u.ID)
		}
	}
}

// TestReadOnlyMemberCannotInjectViaUpdate covers the audit HIGH finding: a
// read-only member must not be able to move one of their own items into a
// victim's share by re-uploading it with the share id (which the reconciler
// would then fan out to every member).
func TestReadOnlyMemberCannotInjectViaUpdate(t *testing.T) {
	st := itemsTestStore(t)
	ctx := context.Background()
	owner := itemsTestUser(t, st, 0)
	ro := itemsTestUser(t, st, 0)

	share, _ := acceptedFolderShare(t, st, owner, ro, false, "n1")
	items := NewItems(st, 0)

	// The read-only member creates their own private item (no share).
	if _, err := items.Save(ctx, ro, "attacker-item", []byte("mine"), ""); err != nil {
		t.Fatalf("create own item: %v", err)
	}
	// Re-uploading it INTO the victim's share must be rejected.
	if _, err := items.Save(ctx, ro, "attacker-item", []byte("mine"), share.ID); err != ErrReadOnlyItem {
		t.Fatalf("injecting into share via update err = %v, want ErrReadOnlyItem", err)
	}
}

func TestReconcilerGrantsNewSharedItem(t *testing.T) {
	st := itemsTestStore(t)
	ctx := context.Background()
	owner := itemsTestUser(t, st, 0)
	recipient := itemsTestUser(t, st, 0)

	share, _ := acceptedFolderShare(t, st, owner, recipient, true, "n1")

	// Owner creates a NEW item in the share via the write path (records a
	// change the reconciler will walk).
	items := NewItems(st, 0)
	newIt, err := items.Save(ctx, owner, "n2", []byte("new"), share.ID)
	if err != nil {
		t.Fatal(err)
	}
	if hasUserItem(t, st, recipient.ID, newIt.ID) {
		t.Fatal("recipient should not yet have access to the new item")
	}

	rs := NewShareSync(st, testLogger(), 0)
	runToFixedPoint(t, st, rs)

	if !hasUserItem(t, st, recipient.ID, newIt.ID) {
		t.Fatal("reconciler did not grant the recipient the new item")
	}
	// A create change was recorded for the recipient on the new item.
	found := false
	chs, _ := st.Read().ChangesAfterGlobal(ctx, 0, 1_000_000)
	for i := range chs {
		if chs[i].UserID == recipient.ID && chs[i].ItemID == newIt.ID && chs[i].Type == model.ChangeCreate {
			found = true
		}
	}
	if !found {
		t.Fatal("no create change for recipient on the new item")
	}
}

func TestReconcilerCollapsesOnShareDeleted(t *testing.T) {
	st := itemsTestStore(t)
	ctx := context.Background()
	owner := itemsTestUser(t, st, 0)
	recipient := itemsTestUser(t, st, 0)

	share, items := acceptedFolderShare(t, st, owner, recipient, true, "n1")
	note := items[1]
	if !hasUserItem(t, st, recipient.ID, note.ID) {
		t.Fatal("precondition: recipient should have the shared note")
	}

	// The share row disappears but items still reference it; a change on the
	// item lets the reconciler walk to it.
	mustWriteSvc(t, st, func(q store.Q) error { return q.DeleteShare(ctx, share.ID) })
	mustWriteSvc(t, st, func(q store.Q) error {
		return q.InsertChange(ctx, &model.Change{
			ID: model.NewID(), UserID: owner.ID, ItemID: note.ID, ItemName: note.Name,
			Type: model.ChangeUpdate, PreviousShareID: share.ID, CreatedTime: 2,
		})
	})

	before := countChangesForUser(t, st, recipient.ID, model.ChangeDelete)
	rs := NewShareSync(st, testLogger(), 0)
	runToFixedPoint(t, st, rs)

	if hasUserItem(t, st, recipient.ID, note.ID) {
		t.Fatal("recipient access should collapse when the share is gone")
	}
	if hasUserItem(t, st, recipient.ID, items[0].ID) {
		t.Fatal("recipient folder access should collapse too")
	}
	if !hasUserItem(t, st, owner.ID, note.ID) {
		t.Fatal("owner must retain access after collapse")
	}
	if countChangesForUser(t, st, recipient.ID, model.ChangeDelete) <= before {
		t.Fatal("no delete change recorded for recipient on collapse")
	}
}

func TestReconcilerCrashReplayIdempotent(t *testing.T) {
	st := itemsTestStore(t)
	ctx := context.Background()
	owner := itemsTestUser(t, st, 0)
	recipient := itemsTestUser(t, st, 0)

	share, _ := acceptedFolderShare(t, st, owner, recipient, true, "n1")
	items := NewItems(st, 0)
	if _, err := items.Save(ctx, owner, "n2", []byte("new"), share.ID); err != nil {
		t.Fatal(err)
	}

	rs := NewShareSync(st, testLogger(), 0)
	runToFixedPoint(t, st, rs)

	// Snapshot converged state.
	wantChanges := countChanges(t, st)
	wantItems := snapshotUserItems(t, st)

	// Simulate a crash after processing but before persisting: roll the cursor
	// all the way back and replay.
	mustWriteSvc(t, st, func(q store.Q) error { return q.KVSet(ctx, shareSyncCursorKey, "0", 1) })
	if err := rs.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}

	if got := countChanges(t, st); got != wantChanges {
		t.Fatalf("replay created changes: got %d, want %d", got, wantChanges)
	}
	if got := snapshotUserItems(t, st); !equalStringSet(got, wantItems) {
		t.Fatalf("replay altered user_items:\n got  %v\n want %v", got, wantItems)
	}
}

func TestReconcilerRepairsMissingUserItems(t *testing.T) {
	st := itemsTestStore(t)
	ctx := context.Background()
	owner := itemsTestUser(t, st, 0)
	recipient := itemsTestUser(t, st, 0)

	_, items := acceptedFolderShare(t, st, owner, recipient, true, "n1")
	note := items[1]

	// A user_items row is lost out of band.
	mustWriteSvc(t, st, func(q store.Q) error {
		_, err := q.DeleteUserItem(ctx, recipient.ID, note.ID)
		return err
	})
	if hasUserItem(t, st, recipient.ID, note.ID) {
		t.Fatal("precondition: row should be deleted")
	}

	before := countChangesForUser(t, st, recipient.ID, model.ChangeCreate)
	rs := NewShareSync(st, testLogger(), 0)
	if err := rs.checkForMissingUserItems(ctx); err != nil {
		t.Fatal(err)
	}

	if !hasUserItem(t, st, recipient.ID, note.ID) {
		t.Fatal("repair pass did not restore the missing user_item")
	}
	if countChangesForUser(t, st, recipient.ID, model.ChangeCreate) <= before {
		t.Fatal("repair pass did not record a create change")
	}
}

func snapshotUserItems(t *testing.T, st store.Store) map[string]bool {
	t.Helper()
	ctx := context.Background()
	// Collect user_items across all items referenced by changes.
	chs, err := st.Read().ChangesAfterGlobal(ctx, 0, 1_000_000)
	if err != nil {
		t.Fatal(err)
	}
	itemIDs := map[string]bool{}
	for i := range chs {
		itemIDs[chs[i].ItemID] = true
	}
	out := map[string]bool{}
	for id := range itemIDs {
		users, err := st.Read().UserIDsByItem(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		for _, u := range users {
			out[u+"|"+id] = true
		}
	}
	return out
}

func equalStringSet(a, b map[string]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if !b[k] {
			return false
		}
	}
	return true
}
