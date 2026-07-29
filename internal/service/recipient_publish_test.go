package service

import (
	"context"
	"errors"
	"testing"

	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/store"
)

// Recipient publishing: an accepted folder-share recipient may publish the
// owner's notes ONLY when the share opts in (allow_recipient_publish), the
// resulting link is owned by the recipient, the note's owner can always tear
// it down, and every way the recipient's access ends also revokes their links.

func setItemEncrypted(t *testing.T, st store.Store, it *model.Item) {
	t.Helper()
	it.JopEncryptionApplied = true
	it.UpdatedTime++
	mustWriteSvc(t, st, func(q store.Q) error { return q.UpdateItem(context.Background(), it) })
}

func TestRecipientPublishRequiresOptInAndAcceptance(t *testing.T) {
	st := itemsTestStore(t)
	ctx := context.Background()
	owner := itemsTestUser(t, st, 0)
	recipient := itemsTestUser(t, st, 0)
	waiting := itemsTestUser(t, st, 0)
	stranger := itemsTestUser(t, st, 0)
	shares := NewShares(st)

	fs, items := acceptedFolderShare(t, st, owner, recipient, false, "n1")
	// A second, never-accepting invitee.
	if _, err := shares.AddRecipient(ctx, owner, fs.ID, waiting.Email, true, "mk"); err != nil {
		t.Fatal(err)
	}

	// Only the owner may flip the setting.
	if err := shares.SetAllowRecipientPublish(ctx, recipient, fs.ID, true); !errors.Is(err, ErrForbidden) {
		t.Fatalf("recipient toggling recipient_publish: err = %v, want ErrForbidden", err)
	}
	if err := shares.SetAllowRecipientPublish(ctx, owner, fs.ID, true); err != nil {
		t.Fatal(err)
	}

	// Accepted (even read-only) recipient may now publish; the link is THEIRS.
	sh, err := shares.PublishNote(ctx, recipient, "notejopn1", "", 0, false, true)
	if err != nil {
		t.Fatalf("recipient publish with opt-in: %v", err)
	}
	if sh.OwnerID != recipient.ID {
		t.Fatalf("publish share owner = %s, want the recipient", sh.OwnerID)
	}

	// A waiting invitee has no user_items rows yet, so the access-scoped note
	// lookup itself misses — even better than a 403 (no oracle about the
	// note's existence). The accepted-status check in PublishNote remains as
	// defense in depth behind it.
	if _, err := shares.PublishNote(ctx, waiting, "notejopn1", "", 0, false, true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("waiting invitee publish: err = %v, want ErrNotFound", err)
	}
	if _, err := shares.PublishNote(ctx, stranger, "notejopn1", "", 0, false, true); !errors.Is(err, ErrNotFound) {
		// The stranger has no access at all, so the note itself is not found.
		t.Fatalf("stranger publish: err = %v, want ErrNotFound", err)
	}

	// Encrypted notes are refused for recipients even with the opt-in.
	encNote := items[1]
	setItemEncrypted(t, st, encNote)
	if _, err := shares.PublishNote(ctx, recipient, encNote.JopID, "", 0, false, true); !errors.Is(err, ErrShareNotAllowed) {
		t.Fatalf("recipient publish of encrypted note: err = %v, want ErrShareNotAllowed", err)
	}
}

// TestOnlyOwnerMayEnableAnonymousEdit pins the write-boundary: recipients (of
// any access level) may publish for read, but only the note's OWNER may enable
// anonymous editing — otherwise a recipient could delegate public write access
// to a note the owner only opted to let them read-publish.
func TestOnlyOwnerMayEnableAnonymousEdit(t *testing.T) {
	st := itemsTestStore(t)
	ctx := context.Background()
	owner := itemsTestUser(t, st, 0)
	ro := itemsTestUser(t, st, 0)
	rw := itemsTestUser(t, st, 0)
	shares := NewShares(st)

	// One folder shared to a read-only AND a read-write recipient.
	fs, _ := acceptedFolderShare(t, st, owner, ro, false, "n1")
	suRW, err := shares.AddRecipient(ctx, owner, fs.ID, rw.Email, true, "mk")
	if err != nil {
		t.Fatal(err)
	}
	if err := shares.Respond(ctx, rw, suRW.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := shares.SetAllowRecipientPublish(ctx, owner, fs.ID, true); err != nil {
		t.Fatal(err)
	}

	// Both recipients may publish (read exposure) but neither may enable
	// anonymous editing — not even the write-capable one.
	if _, err := shares.PublishNote(ctx, ro, "notejopn1", "", 0, false, true); err != nil {
		t.Fatalf("read-only recipient plain publish: %v", err)
	}
	if _, err := shares.PublishNote(ctx, ro, "notejopn1", "", 0, true, true); !errors.Is(err, ErrForbidden) {
		t.Fatalf("read-only recipient anonymous-edit publish: err = %v, want ErrForbidden", err)
	}
	if _, err := shares.PublishNote(ctx, rw, "notejopn1", "", 0, true, true); !errors.Is(err, ErrForbidden) {
		t.Fatalf("read-write recipient anonymous-edit publish: err = %v, want ErrForbidden", err)
	}
	// The owner always may.
	if _, err := shares.PublishNote(ctx, owner, "notejopn1", "", 0, true, true); err != nil {
		t.Fatalf("owner anonymous-edit publish: %v", err)
	}
}

// TestServableNoteCannotDriftToAnotherOwner pins the fix for the publish-link
// re-targeting IDOR: serving must key off the share's immutable ItemID, never
// re-resolve by (owner, jop_id) — which is access-scoped and could drift onto
// a different owner's note once the publisher removes a colliding decoy item.
func TestServableNoteCannotDriftToAnotherOwner(t *testing.T) {
	st := itemsTestStore(t)
	ctx := context.Background()
	bob := itemsTestUser(t, st, 0)   // the victim: owns the real note
	alice := itemsTestUser(t, st, 0) // the attacker: a read-only recipient
	shares := NewShares(st)

	const jop = "colliderjopidcolliderjopid000001"
	bobItem := makeItem(t, st, bob, "bob-note", jop, "", model.JopNote, "")
	// Alice fabricates her OWN item with the SAME jop id, and separately has
	// read access to Bob's item (as a folder-share recipient would).
	aliceDecoy := makeItem(t, st, alice, "alice-decoy", jop, "", model.JopNote, "")
	mustWriteSvc(t, st, func(q store.Q) error {
		_, err := q.CreateUserItem(ctx, alice.ID, bobItem.ID, 1)
		return err
	})

	// A publish share Alice created "over her decoy" (ItemID = her item),
	// anonymous-edit on — exactly what the bypass produced before the fix.
	share := &model.Share{ID: model.NewID(), OwnerID: alice.ID, ItemID: aliceDecoy.ID,
		Type: model.ShareNote, NoteID: jop, AllowAnonymousEdit: true, CreatedTime: 1, UpdatedTime: 1}
	mustWriteSvc(t, st, func(q store.Q) error { return q.CreateShare(ctx, share) })

	// While the decoy exists, the link serves ALICE'S OWN note — never Bob's.
	if it, err := shares.ServableNote(ctx, share); err != nil || it == nil || it.ID != aliceDecoy.ID {
		t.Fatalf("ServableNote should serve the publisher's own item, got %+v err=%v", it, err)
	}

	// Alice deletes her decoy to try to make the old (owner, jop_id) lookup
	// drift onto Bob's note. Bound to ItemID, the link now 404s instead.
	mustWriteSvc(t, st, func(q store.Q) error { return q.DeleteItemByID(ctx, aliceDecoy.ID) })
	if it, err := shares.ServableNote(ctx, share); err != nil || it != nil {
		t.Fatalf("after decoy deletion ServableNote must be nil (404), got %+v err=%v", it, err)
	}
	// Bob's note is untouched and was never exposed.
	if it, _ := st.Read().ItemByID(ctx, bobItem.ID); it == nil || it.UserID != bob.ID {
		t.Fatal("victim's note must be intact")
	}
}

func TestOwnerAndRecipientPublishCoexistAndOwnerSeesBoth(t *testing.T) {
	st := itemsTestStore(t)
	ctx := context.Background()
	owner := itemsTestUser(t, st, 0)
	recipient := itemsTestUser(t, st, 0)
	shares := NewShares(st)

	fs, _ := acceptedFolderShare(t, st, owner, recipient, true, "n1")
	if err := shares.SetAllowRecipientPublish(ctx, owner, fs.ID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := shares.PublishNote(ctx, owner, "notejopn1", "", 0, false, true); err != nil {
		t.Fatal(err)
	}
	recShare, err := shares.PublishNote(ctx, recipient, "notejopn1", "", 0, false, true)
	if err != nil {
		t.Fatal(err)
	}

	// Owner's view: both links, exactly one their own, the other attributed.
	info, err := shares.ShareInfoByJopID(ctx, owner, "notejopn1")
	if err != nil {
		t.Fatal(err)
	}
	if len(info.NoteShares) != 2 {
		t.Fatalf("owner sees %d publish links, want 2", len(info.NoteShares))
	}
	var ownCount int
	for _, v := range info.NoteShares {
		if v.Own {
			ownCount++
		} else if v.PublisherEmail != recipient.Email {
			t.Fatalf("foreign link attributed to %q, want %q", v.PublisherEmail, recipient.Email)
		}
	}
	if ownCount != 1 {
		t.Fatalf("owner should own exactly 1 of the links, got %d", ownCount)
	}

	// Recipient's view: only their own link.
	rinfo, err := shares.ShareInfoByJopID(ctx, recipient, "notejopn1")
	if err != nil {
		t.Fatal(err)
	}
	if len(rinfo.NoteShares) != 1 || !rinfo.NoteShares[0].Own {
		t.Fatalf("recipient view = %+v, want just their own link", rinfo.NoteShares)
	}

	// The note's owner can delete the recipient's link; a third user cannot.
	third := itemsTestUser(t, st, 0)
	if err := shares.DeleteShare(ctx, third, recShare.ID); !errors.Is(err, ErrForbidden) {
		t.Fatalf("third-party delete: err = %v, want ErrForbidden", err)
	}
	if err := shares.DeleteShare(ctx, owner, recShare.ID); err != nil {
		t.Fatalf("note owner deleting recipient link: %v", err)
	}
	if got, _ := st.Read().ShareByID(ctx, recShare.ID); got != nil {
		t.Fatal("recipient link should be gone")
	}
	// Folder shares stay strictly owner-only to delete.
	if err := shares.DeleteShare(ctx, recipient, fs.ID); !errors.Is(err, ErrForbidden) {
		t.Fatalf("recipient deleting the folder share: err = %v, want ErrForbidden", err)
	}
}

// TestRecipientPublishRevocation: every path that ends a recipient's access
// also removes their publish links — but never links over their OWN notes.
func TestRecipientPublishRevocation(t *testing.T) {
	ctx := context.Background()

	type scenario struct {
		name   string
		revoke func(t *testing.T, st store.Store, shares *Shares, owner, recipient *model.User, fsID, suID string)
	}
	scenarios := []scenario{
		{"Leave", func(t *testing.T, st store.Store, shares *Shares, owner, recipient *model.User, fsID, suID string) {
			if err := shares.Leave(ctx, recipient, suID); err != nil {
				t.Fatal(err)
			}
		}},
		{"OwnerRemoves", func(t *testing.T, st store.Store, shares *Shares, owner, recipient *model.User, fsID, suID string) {
			if err := shares.RemoveShareUser(ctx, owner, suID); err != nil {
				t.Fatal(err)
			}
		}},
		{"FolderUnshare", func(t *testing.T, st store.Store, shares *Shares, owner, recipient *model.User, fsID, suID string) {
			if err := shares.DeleteShare(ctx, owner, fsID); err != nil {
				t.Fatal(err)
			}
		}},
		{"OptInWithdrawn", func(t *testing.T, st store.Store, shares *Shares, owner, recipient *model.User, fsID, suID string) {
			if err := shares.SetAllowRecipientPublish(ctx, owner, fsID, false); err != nil {
				t.Fatal(err)
			}
		}},
	}

	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			st := itemsTestStore(t)
			owner := itemsTestUser(t, st, 0)
			recipient := itemsTestUser(t, st, 0)
			shares := NewShares(st)

			fs, _ := acceptedFolderShare(t, st, owner, recipient, true, "n1")
			su, err := st.Read().ShareUserByShareAndUser(ctx, fs.ID, recipient.ID)
			if err != nil || su == nil {
				t.Fatalf("membership lookup: %v %v", su, err)
			}
			if err := shares.SetAllowRecipientPublish(ctx, owner, fs.ID, true); err != nil {
				t.Fatal(err)
			}
			recShare, err := shares.PublishNote(ctx, recipient, "notejopn1", "", 0, false, true)
			if err != nil {
				t.Fatal(err)
			}
			// The recipient also has a note of their OWN inside the share
			// (created via write access), published — that link must survive.
			ownNote := makeItem(t, st, recipient, "own", "notejopown", fs.ID, model.JopNote, "folderjop")
			_ = ownNote
			ownShare, err := shares.PublishNote(ctx, recipient, "notejopown", "", 0, false, true)
			if err != nil {
				t.Fatal(err)
			}

			sc.revoke(t, st, shares, owner, recipient, fs.ID, su.ID)

			if got, _ := st.Read().ShareByID(ctx, recShare.ID); got != nil {
				t.Fatalf("%s: recipient link over the owner's note should be revoked", sc.name)
			}
			if got, _ := st.Read().ShareByID(ctx, ownShare.ID); got == nil {
				t.Fatalf("%s: link over the recipient's OWN note must survive", sc.name)
			}
		})
	}
}

func TestMayPublishMatrix(t *testing.T) {
	st := itemsTestStore(t)
	ctx := context.Background()
	owner := itemsTestUser(t, st, 0)
	recipient := itemsTestUser(t, st, 0)
	stranger := itemsTestUser(t, st, 0)
	shares := NewShares(st)

	fs, items := acceptedFolderShare(t, st, owner, recipient, false, "n1", "n2")

	check := func(u *model.User, jopID string, want bool, label string) {
		t.Helper()
		got, err := shares.MayPublish(ctx, u, jopID)
		if err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		if got != want {
			t.Fatalf("%s: MayPublish = %v, want %v", label, got, want)
		}
	}

	check(owner, "notejopn1", true, "owner always may")
	check(recipient, "notejopn1", false, "recipient without opt-in")
	check(stranger, "notejopn1", false, "stranger (no access)")
	check(owner, "folderjop", false, "folders are not publishable")

	if err := shares.SetAllowRecipientPublish(ctx, owner, fs.ID, true); err != nil {
		t.Fatal(err)
	}
	check(recipient, "notejopn1", true, "recipient with opt-in")

	setItemEncrypted(t, st, items[2])
	check(recipient, items[2].JopID, false, "encrypted note for recipient")
	check(owner, items[2].JopID, true, "owner may publish even encrypted (service refuses later paths)")
}
