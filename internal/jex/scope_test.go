package jex

import (
	"bytes"
	"context"
	"testing"

	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/serial"
	"curtisanalytical.com/noplin/internal/service"
	"curtisanalytical.com/noplin/internal/store"
)

// jopIDSet collects the jop ids of a meta slice for membership assertions.
func jopIDSet(metas []model.Item) map[string]bool {
	s := map[string]bool{}
	for _, m := range metas {
		s[m.JopID] = true
	}
	return s
}

func TestOwnedAndSharedSplit(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	owner := newTestUser(t, st, "owner@example.com")
	items := service.NewItems(st, 0)
	f := seedFixture(t, items, owner)

	// A second user owns an item and shares it INTO the owner's account via a
	// user_items grant.
	other := newTestUser(t, st, "other@example.com")
	otherItems := service.NewItems(st, 0)
	sharedID := model.NewID()
	shared := doc(true, "Shared note", "hi",
		"id", sharedID, "parent_id", "", "created_time", serial.FormatTime(9000),
		"updated_time", serial.FormatTime(9000), "type_", "1")
	if _, err := otherItems.Save(ctx, other, sharedID+".md", shared.Bytes(), ""); err != nil {
		t.Fatal(err)
	}
	// Grant the owner access to other's item.
	otherItem, err := st.Read().ItemByName(ctx, other.ID, sharedID+".md")
	if err != nil || otherItem == nil {
		t.Fatalf("read other's item: %v", err)
	}
	if err := st.WriteTx(ctx, func(q store.Q) error {
		_, e := q.CreateUserItem(ctx, owner.ID, otherItem.ID, 1)
		return e
	}); err != nil {
		t.Fatal(err)
	}

	owned, err := OwnedMetas(ctx, st.Read(), owner.ID)
	if err != nil {
		t.Fatal(err)
	}
	ownedSet := jopIDSet(owned)
	if ownedSet[sharedID] {
		t.Error("OwnedMetas must not include a shared-in item")
	}
	for _, id := range []string{f.folderID, f.note1ID, f.note2ID, f.resourceID, f.tagID, f.noteTagID} {
		if !ownedSet[id] {
			t.Errorf("OwnedMetas missing owned item %s", id)
		}
	}

	sharedMetas, err := SharedMetas(ctx, st.Read(), owner.ID)
	if err != nil {
		t.Fatal(err)
	}
	sharedSet := jopIDSet(sharedMetas)
	if !sharedSet[sharedID] {
		t.Error("SharedMetas must include the shared-in item")
	}
	if sharedSet[f.folderID] {
		t.Error("SharedMetas must not include the owner's own item")
	}
}

func TestSubtreeMetasCollection(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	user := newTestUser(t, st, "a@example.com")
	items := service.NewItems(st, 0)
	f := seedFixture(t, items, user)

	// A nested subfolder under folder A, with its own note.
	subID := model.NewID()
	sub := doc(true, "Sub", "",
		"id", subID, "parent_id", f.folderID, "created_time", serial.FormatTime(6000),
		"updated_time", serial.FormatTime(6000), "type_", "2")
	mustSave(t, items, user, subID+".md", sub.Bytes())
	subNoteID := model.NewID()
	subNote := doc(true, "Sub note", "nested body",
		"id", subNoteID, "parent_id", subID, "created_time", serial.FormatTime(6100),
		"updated_time", serial.FormatTime(6100), "type_", "1")
	mustSave(t, items, user, subNoteID+".md", subNote.Bytes())

	// An unrelated top-level folder + note that must NOT be collected.
	otherFolderID := model.NewID()
	otherFolder := doc(true, "Other", "",
		"id", otherFolderID, "parent_id", "", "created_time", serial.FormatTime(7000),
		"updated_time", serial.FormatTime(7000), "type_", "2")
	mustSave(t, items, user, otherFolderID+".md", otherFolder.Bytes())
	otherNoteID := model.NewID()
	otherNote := doc(true, "Other note", "x",
		"id", otherNoteID, "parent_id", otherFolderID, "created_time", serial.FormatTime(7100),
		"updated_time", serial.FormatTime(7100), "type_", "1")
	mustSave(t, items, user, otherNoteID+".md", otherNote.Bytes())

	metas, err := SubtreeMetas(ctx, st.Read(), user.ID, f.folderID)
	if err != nil {
		t.Fatalf("SubtreeMetas: %v", err)
	}
	set := jopIDSet(metas)

	want := []string{
		f.folderID, f.note1ID, f.note2ID, // folder + its notes
		f.resourceID,         // linked from note1 body
		f.tagID, f.noteTagID, // tag + note_tag on note1
		subID, subNoteID, // nested folder + note (BFS)
	}
	for _, id := range want {
		if !set[id] {
			t.Errorf("SubtreeMetas missing %s", id)
		}
	}
	for _, id := range []string{otherFolderID, otherNoteID} {
		if set[id] {
			t.Errorf("SubtreeMetas leaked unrelated item %s", id)
		}
	}

	// A non-existent / non-folder id yields no metas.
	if empty, err := SubtreeMetas(ctx, st.Read(), user.ID, model.NewID()); err != nil || len(empty) != 0 {
		t.Fatalf("SubtreeMetas on unknown folder = %v err=%v", empty, err)
	}
}

// TestSubtreeMetasCycleGuard ensures a jop_parent_id cycle terminates.
func TestSubtreeMetasCycleGuard(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	user := newTestUser(t, st, "a@example.com")
	items := service.NewItems(st, 0)

	aID := model.NewID()
	bID := model.NewID()
	// A's parent is B and B's parent is A: a cycle.
	a := doc(true, "A", "", "id", aID, "parent_id", bID,
		"created_time", serial.FormatTime(1000), "updated_time", serial.FormatTime(1000), "type_", "2")
	b := doc(true, "B", "", "id", bID, "parent_id", aID,
		"created_time", serial.FormatTime(1000), "updated_time", serial.FormatTime(1000), "type_", "2")
	mustSave(t, items, user, aID+".md", a.Bytes())
	mustSave(t, items, user, bID+".md", b.Bytes())

	metas, err := SubtreeMetas(ctx, st.Read(), user.ID, aID)
	if err != nil {
		t.Fatalf("SubtreeMetas cycle: %v", err)
	}
	set := jopIDSet(metas)
	if !set[aID] || !set[bID] {
		t.Fatalf("cycle walk should still collect both folders: %v", set)
	}
}

// TestExportItemsSkipEncrypted verifies encrypted items are skipped and counted
// only when skipEncrypted is set.
func TestExportItemsSkipEncrypted(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	user := newTestUser(t, st, "a@example.com")
	items := service.NewItems(st, 0)

	plainID := model.NewID()
	plain := doc(true, "Plain", "body",
		"id", plainID, "parent_id", "", "created_time", serial.FormatTime(1000),
		"updated_time", serial.FormatTime(1000), "type_", "1")
	mustSave(t, items, user, plainID+".md", plain.Bytes())

	encID := model.NewID()
	enc := doc(true, "", "",
		"id", encID, "parent_id", "", "encryption_cipher_text", "JED01xxxx",
		"encryption_applied", "1", "created_time", serial.FormatTime(2000),
		"updated_time", serial.FormatTime(2000), "type_", "1")
	mustSave(t, items, user, encID+".md", enc.Bytes())

	metas, err := st.Read().ListItemMetas(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}

	// skipEncrypted=true: the encrypted note is left out and counted.
	var buf bytes.Buffer
	stats, err := ExportItems(ctx, st.Read(), user.ID, metas, &buf, true)
	if err != nil {
		t.Fatal(err)
	}
	if stats.EncryptedSkipped != 1 {
		t.Fatalf("EncryptedSkipped = %d, want 1", stats.EncryptedSkipped)
	}
	entries := readTar(t, buf.Bytes())
	if _, ok := entries[encID+".md"]; ok {
		t.Error("encrypted item should be skipped from the archive")
	}
	if _, ok := entries[plainID+".md"]; !ok {
		t.Error("plain item should be present")
	}

	// skipEncrypted=false: the encrypted note is exported verbatim.
	var buf2 bytes.Buffer
	stats2, err := ExportItems(ctx, st.Read(), user.ID, metas, &buf2, false)
	if err != nil {
		t.Fatal(err)
	}
	if stats2.EncryptedSkipped != 0 {
		t.Fatalf("EncryptedSkipped with skip off = %d, want 0", stats2.EncryptedSkipped)
	}
	if _, ok := readTar(t, buf2.Bytes())[encID+".md"]; !ok {
		t.Error("encrypted item must be present when skipEncrypted is false")
	}
}
