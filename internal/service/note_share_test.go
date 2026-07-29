package service

import (
	"context"
	"errors"
	"testing"

	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/store"
)

// Web-only note-user shares (type 100): created accepted, confer web access
// only, and must NEVER surface on the sync wire — no user_items rows, no
// change rows, no /api/shares* visibility, and no write path through sync.

func TestShareNoteWithUserValidation(t *testing.T) {
	st := itemsTestStore(t)
	ctx := context.Background()
	owner := itemsTestUser(t, st, 0)
	recipient := itemsTestUser(t, st, 0)
	shares := NewShares(st)

	folder := makeItem(t, st, owner, "folder", "nsfold", "", model.JopFolder, "")
	_ = folder
	note := makeItem(t, st, owner, "note", "nsnote", "", model.JopNote, "nsfold")
	enc := makeItem(t, st, owner, "enc", "nsenc", "", model.JopNote, "nsfold")
	setItemEncrypted(t, st, enc)

	su, err := shares.ShareNoteWithUser(ctx, owner, "nsnote", recipient.Email, true)
	if err != nil {
		t.Fatal(err)
	}
	if su.Status != model.ShareAccepted || !su.CanWrite {
		t.Fatalf("membership should be accepted+can_write, got %+v", su)
	}
	if _, err := shares.ShareNoteWithUser(ctx, owner, "nsnote", recipient.Email, false); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("duplicate share: err = %v, want ErrDuplicate", err)
	}
	if _, err := shares.ShareNoteWithUser(ctx, owner, "nsnote", "no@one.here", false); !errors.Is(err, ErrUnknownRecipient) {
		t.Fatalf("unknown email: err = %v, want ErrUnknownRecipient", err)
	}
	if _, err := shares.ShareNoteWithUser(ctx, owner, "nsnote", owner.Email, false); !errors.Is(err, ErrShareNotAllowed) {
		t.Fatalf("self share: err = %v, want ErrShareNotAllowed", err)
	}
	if _, err := shares.ShareNoteWithUser(ctx, owner, "nsenc", recipient.Email, false); !errors.Is(err, ErrShareNotAllowed) {
		t.Fatalf("encrypted note: err = %v, want ErrShareNotAllowed", err)
	}
	if _, err := shares.ShareNoteWithUser(ctx, owner, "nsfold", recipient.Email, false); !errors.Is(err, ErrShareNotAllowed) {
		t.Fatalf("folder: err = %v, want ErrShareNotAllowed", err)
	}
	_ = note

	// A folder-share recipient must not be able to re-share the owner's note.
	fowner := itemsTestUser(t, st, 0)
	frecip := itemsTestUser(t, st, 0)
	third := itemsTestUser(t, st, 0)
	acceptedFolderShare(t, st, fowner, frecip, true, "n1")
	if _, err := shares.ShareNoteWithUser(ctx, frecip, "notejopn1", third.Email, false); !errors.Is(err, ErrForbidden) {
		t.Fatalf("folder recipient re-sharing: err = %v, want ErrForbidden", err)
	}
}

// TestNoteShareNeverSyncs pins the entire never-on-the-wire property.
func TestNoteShareNeverSyncs(t *testing.T) {
	st := itemsTestStore(t)
	ctx := context.Background()
	owner := itemsTestUser(t, st, 0)
	recipient := itemsTestUser(t, st, 0)
	shares := NewShares(st)

	note := makeItem(t, st, owner, "note", "wire1", "", model.JopNote, "")
	if _, err := shares.ShareNoteWithUser(ctx, owner, "wire1", recipient.Email, true); err != nil {
		t.Fatal(err)
	}

	// No access rows, no change rows, no stamp.
	if ok, _ := st.Read().UserItemExists(ctx, recipient.ID, note.ID); ok {
		t.Fatal("note-user share must not create user_items rows")
	}
	if got := countChangesForUser(t, st, recipient.ID, model.ChangeCreate); got != 0 {
		t.Fatalf("recipient has %d change rows, want 0", got)
	}
	if it, _ := st.Read().ItemMetaByID(ctx, note.ID); it.JopShareID != "" {
		t.Fatal("note-user share must not stamp share_id onto the item")
	}

	// The reconciler's repair pass grants nothing either.
	rs := NewShareSync(st, testLogger(), 0)
	if err := rs.checkForMissingUserItems(ctx); err != nil {
		t.Fatal(err)
	}
	if ok, _ := st.Read().UserItemExists(ctx, recipient.ID, note.ID); ok {
		t.Fatal("reconciler must ignore note-user shares")
	}

	// SharesFor (GET /api/shares owned half) hides type-100.
	owned, err := shares.SharesFor(ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	for _, sh := range owned {
		if sh.Type == model.ShareNoteUser {
			t.Fatal("SharesFor leaked a note-user share")
		}
	}
	// IncomingInvitations (participated half + /api/share_users) hides it.
	invs, err := shares.IncomingInvitations(ctx, recipient)
	if err != nil {
		t.Fatal(err)
	}
	if len(invs) != 0 {
		t.Fatalf("IncomingInvitations leaked %d note-user memberships", len(invs))
	}
	// A sync client PATCHing the membership (accept) is refused structurally.
	su, _ := st.Read().ShareUserByShareAndUser(ctx, mustNoteShare(t, st, owner.ID, "wire1").ID, recipient.ID)
	if err := shares.Respond(ctx, recipient, su.ID, true); !errors.Is(err, ErrShareNotAllowed) {
		t.Fatalf("Respond on a note-user membership: err = %v, want ErrShareNotAllowed", err)
	}
}

func mustNoteShare(t *testing.T, st store.Store, ownerID, jopID string) *model.Share {
	t.Helper()
	owned, err := st.Read().SharesByOwner(context.Background(), ownerID)
	if err != nil {
		t.Fatal(err)
	}
	for i := range owned {
		if owned[i].Type == model.ShareNoteUser && owned[i].NoteID == jopID {
			return &owned[i]
		}
	}
	t.Fatal("note-user share not found")
	return nil
}

// TestStampingHardening: a malicious sync client stamping items with a
// type-100 (or type-1) share id gains neither write access nor an audience.
func TestStampingHardening(t *testing.T) {
	st := itemsTestStore(t)
	ctx := context.Background()
	owner := itemsTestUser(t, st, 0)
	recipient := itemsTestUser(t, st, 0)
	shares := NewShares(st)
	items := NewItems(st, 0)

	makeItem(t, st, owner, "note", "hard1", "", model.JopNote, "")
	if _, err := shares.ShareNoteWithUser(ctx, owner, "hard1", recipient.Email, true); err != nil {
		t.Fatal(err)
	}
	ns := mustNoteShare(t, st, owner.ID, "hard1")

	// The recipient (who even holds can_write on the type-100 membership)
	// uploads an item stamped with the note-user share id: refused. The stamp
	// rides the serialized share_id prop, exactly as a sync client sends it.
	content := []byte("evil\n\nid: deadbeefdeadbeefdeadbeefdeadbeef\nparent_id: \nshare_id: " + ns.ID + "\ntype_: 1")
	if _, err := items.Save(ctx, recipient, "deadbeefdeadbeefdeadbeefdeadbeef.md", content, ""); !errors.Is(err, ErrReadOnlyItem) {
		t.Fatalf("stamped upload into a type-100 share: err = %v, want ErrReadOnlyItem", err)
	}

	// Even the OWNER cannot stamp their own item with a non-folder share id:
	// canCreateInShare's type check precedes the owner short-circuit, so the
	// write is refused rather than stored. This prevents a self-inflicted
	// orphan share_id (which GET /api/shares omits) from reaching a Joplin
	// client, whose consistency checker would delete the item locally AND
	// remotely. No legitimate path ever stamps a non-folder id.
	if _, err := items.Save(ctx, owner, "cafebabecafebabecafebabecafebabe.md",
		[]byte("mine\n\nid: cafebabecafebabecafebabecafebabe\nparent_id: \nshare_id: "+ns.ID+"\ntype_: 1"), ""); !errors.Is(err, ErrReadOnlyItem) {
		t.Fatalf("owner stamping a non-folder share id: err = %v, want ErrReadOnlyItem", err)
	}
	// And nothing fanned out to the note-share member.
	if got := countChangesForUser(t, st, recipient.ID, model.ChangeCreate); got != 0 {
		t.Fatalf("type-100 stamp fanned out %d changes to the member, want 0", got)
	}
}

// TestNoteShareLifecycle: leave/remove reap the empty share row; the owner's
// DeleteShare removes memberships with the share.
func TestNoteShareLifecycle(t *testing.T) {
	st := itemsTestStore(t)
	ctx := context.Background()
	owner := itemsTestUser(t, st, 0)
	r1 := itemsTestUser(t, st, 0)
	r2 := itemsTestUser(t, st, 0)
	shares := NewShares(st)

	makeItem(t, st, owner, "note", "life1", "", model.JopNote, "")
	su1, err := shares.ShareNoteWithUser(ctx, owner, "life1", r1.Email, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := shares.ShareNoteWithUser(ctx, owner, "life1", r2.Email, true); err != nil {
		t.Fatal(err)
	}
	ns := mustNoteShare(t, st, owner.ID, "life1")

	// r1 leaves: share survives (r2 remains).
	if err := shares.Leave(ctx, r1, su1.ID); err != nil {
		t.Fatal(err)
	}
	if sh, _ := st.Read().ShareByID(ctx, ns.ID); sh == nil {
		t.Fatal("share must survive while members remain")
	}
	// Owner removes r2: last member gone, the share row is reaped.
	su2, _ := st.Read().ShareUserByShareAndUser(ctx, ns.ID, r2.ID)
	if err := shares.RemoveShareUser(ctx, owner, su2.ID); err != nil {
		t.Fatal(err)
	}
	if sh, _ := st.Read().ShareByID(ctx, ns.ID); sh != nil {
		t.Fatal("empty note-user share should be reaped")
	}

	// Re-share and unshare wholesale via DeleteShare (owner-only).
	if _, err := shares.ShareNoteWithUser(ctx, owner, "life1", r1.Email, false); err != nil {
		t.Fatal(err)
	}
	ns2 := mustNoteShare(t, st, owner.ID, "life1")
	if err := shares.DeleteShare(ctx, r1, ns2.ID); !errors.Is(err, ErrForbidden) {
		t.Fatalf("recipient DeleteShare: err = %v, want ErrForbidden", err)
	}
	if err := shares.DeleteShare(ctx, owner, ns2.ID); err != nil {
		t.Fatal(err)
	}
	if sus, _ := st.Read().ShareUsersByShare(ctx, ns2.ID); len(sus) != 0 {
		t.Fatalf("memberships should die with the share, %d remain", len(sus))
	}
}
