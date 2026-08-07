package service

import (
	"context"
	"errors"
	"strconv"
	"testing"

	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/serial"
)

func TestWipeOwnedDataClearsSharesAndItems(t *testing.T) {
	st := itemsTestStore(t)
	ctx := context.Background()
	owner := itemsTestUser(t, st, 0)
	recipient := itemsTestUser(t, st, 0)
	items := NewItems(st, 0)
	shares := NewShares(st)
	shares.SetItems(items)
	ad := NewAccountData(st, items, shares)

	// Owner: folder + note + published note + folder share to recipient.
	folderID := model.NewID()
	noteID := model.NewID()
	mustSaveMD(t, items, owner, folderID, 2, "", "Book")
	mustSaveMD(t, items, owner, noteID, 1, folderID, "Note")
	if _, err := shares.PublishNote(ctx, owner, noteID, "", 0, false, false); err != nil {
		t.Fatal(err)
	}
	fs, err := shares.CreateFolderShare(ctx, owner, folderID, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := shares.AddRecipient(ctx, owner, fs.ID, recipient.Email, true, ""); err != nil {
		t.Fatal(err)
	}

	// Recipient also has their own note that must survive.
	recNote := model.NewID()
	mustSaveMD(t, items, recipient, recNote, 1, "", "Keep")

	stats, err := ad.WipeOwnedData(ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	if stats.ItemsDeleted < 2 {
		t.Fatalf("items deleted = %d, want >= 2", stats.ItemsDeleted)
	}
	if stats.SharesDeleted < 1 {
		t.Fatalf("shares deleted = %d, want >= 1", stats.SharesDeleted)
	}

	metas, err := st.Read().ListItemMetas(ctx, owner.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range metas {
		if m.UserID == owner.ID {
			t.Fatalf("owner still has owned item %s", m.Name)
		}
	}
	if n, _ := st.Read().CountPublishedSharesByOwner(ctx, owner.ID); n != 0 {
		t.Fatalf("published shares left = %d", n)
	}
	ownedShares, _ := st.Read().SharesByOwner(ctx, owner.ID)
	if len(ownedShares) != 0 {
		t.Fatalf("owned shares left: %+v", ownedShares)
	}
	// Recipient's own note remains.
	if it, _ := st.Read().ItemByJopID(ctx, recipient.ID, recNote); it == nil {
		t.Fatal("recipient note wiped")
	}
	u, _ := st.Read().UserByID(ctx, owner.ID)
	if u == nil || u.Email == "" {
		t.Fatal("user row must remain")
	}
	if u.TotalSize != 0 {
		t.Fatalf("total_size = %d, want 0", u.TotalSize)
	}
}

func TestDeleteNotebookSubtree(t *testing.T) {
	st := itemsTestStore(t)
	ctx := context.Background()
	owner := itemsTestUser(t, st, 0)
	items := NewItems(st, 0)
	shares := NewShares(st)
	shares.SetItems(items)
	ad := NewAccountData(st, items, shares)

	root := model.NewID()
	child := model.NewID()
	note1 := model.NewID()
	note2 := model.NewID()
	other := model.NewID()
	mustSaveMD(t, items, owner, root, 2, "", "Root")
	mustSaveMD(t, items, owner, child, 2, root, "Child")
	mustSaveMD(t, items, owner, note1, 1, root, "N1")
	mustSaveMD(t, items, owner, note2, 1, child, "N2")
	mustSaveMD(t, items, owner, other, 2, "", "KeepMe")

	if _, err := shares.CreateFolderShare(ctx, owner, root, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := shares.PublishNote(ctx, owner, note1, "", 0, false, false); err != nil {
		t.Fatal(err)
	}

	stats, err := ad.DeleteNotebookSubtree(ctx, owner, root)
	if err != nil {
		t.Fatal(err)
	}
	if stats.FoldersDeleted != 2 || stats.NotesDeleted != 2 {
		t.Fatalf("stats = %+v", stats)
	}
	if it, _ := st.Read().ItemByJopID(ctx, owner.ID, root); it != nil {
		t.Fatal("root folder still present")
	}
	if it, _ := st.Read().ItemByJopID(ctx, owner.ID, note2); it != nil {
		t.Fatal("nested note still present")
	}
	if it, _ := st.Read().ItemByJopID(ctx, owner.ID, other); it == nil {
		t.Fatal("unrelated notebook deleted")
	}
	if n, _ := st.Read().SharesByOwner(ctx, owner.ID); len(n) != 0 {
		t.Fatalf("shares left: %+v", n)
	}
}

func TestDeleteNotebookSubtreeForbiddenForNonOwner(t *testing.T) {
	st := itemsTestStore(t)
	ctx := context.Background()
	owner := itemsTestUser(t, st, 0)
	other := itemsTestUser(t, st, 0)
	items := NewItems(st, 0)
	shares := NewShares(st)
	ad := NewAccountData(st, items, shares)
	fid := model.NewID()
	mustSaveMD(t, items, owner, fid, 2, "", "Book")
	if _, err := ad.DeleteNotebookSubtree(ctx, other, fid); !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrForbidden) {
		// other cannot see the folder via access-scoped read → NotFound
		t.Fatalf("err = %v, want not found/forbidden", err)
	}
}

func mustSaveMD(t *testing.T, items *Items, user *model.User, id string, typ int, parent, title string) {
	t.Helper()
	var body string
	if typ == model.JopNote {
		body = title + "\n\nbody\n\n" +
			"id: " + id + "\n" +
			"parent_id: " + parent + "\n" +
			"created_time: " + serial.FormatTime(1000) + "\n" +
			"updated_time: " + serial.FormatTime(1000) + "\n" +
			"type_: 1"
	} else {
		body = title + "\n\n\n" +
			"id: " + id + "\n" +
			"parent_id: " + parent + "\n" +
			"created_time: " + serial.FormatTime(1000) + "\n" +
			"updated_time: " + serial.FormatTime(1000) + "\n" +
			"type_: " + strconv.Itoa(typ)
	}
	if _, err := items.Save(context.Background(), user, id+".md", []byte(body), ""); err != nil {
		t.Fatalf("save %s: %v", id, err)
	}
}
