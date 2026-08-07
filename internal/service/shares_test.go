package service

import (
	"context"
	"errors"
	"testing"

	"golang.org/x/crypto/bcrypt"

	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/store"
)

func TestPublishNoteCreatesType1Share(t *testing.T) {
	st := itemsTestStore(t)
	ctx := context.Background()
	owner := itemsTestUser(t, st, 0)
	shares := NewShares(st)

	makeItem(t, st, owner, "note", "notejop", "", model.JopNote, "folderjop")

	const password = "s3cret!"
	const expiry = int64(1893456000000)
	share, err := shares.PublishNote(ctx, owner, "notejop", password, expiry, false, true)
	if err != nil {
		t.Fatal(err)
	}
	if share.Type != model.ShareNote {
		t.Fatalf("type = %d, want ShareNote", share.Type)
	}
	if share.ExpiresTime != expiry {
		t.Fatalf("expiry = %d, want %d", share.ExpiresTime, expiry)
	}
	if bcrypt.CompareHashAndPassword([]byte(share.PasswordHash), []byte(password)) != nil {
		t.Fatal("stored password hash does not verify against the password")
	}
	// Type-1 shares create no user_items fan-out.
	if got := countChangesForUser(t, st, owner.ID, model.ChangeCreate); got != 0 {
		t.Fatalf("publish should not fan out; got %d create changes", got)
	}

	// Public fetch returns the note share; folder shares would 404 (nil).
	pub, err := shares.PublicNoteShare(ctx, share.ID)
	if err != nil || pub == nil || pub.ID != share.ID {
		t.Fatalf("PublicNoteShare = %v, %v", pub, err)
	}

	// Re-publishing is idempotent and updates password/expiry.
	share2, err := shares.PublishNote(ctx, owner, "notejop", "", 0, false, true)
	if err != nil {
		t.Fatal(err)
	}
	if share2.ID != share.ID {
		t.Fatal("re-publish should reuse the same share")
	}
	if share2.PasswordHash != "" || share2.ExpiresTime != 0 {
		t.Fatal("re-publish did not clear password/expiry")
	}
}

func TestPublishNoteRejectsFolder(t *testing.T) {
	st := itemsTestStore(t)
	ctx := context.Background()
	owner := itemsTestUser(t, st, 0)
	shares := NewShares(st)
	makeItem(t, st, owner, "folder", "folderjop", "", model.JopFolder, "")

	if _, err := shares.PublishNote(ctx, owner, "folderjop", "", 0, false, true); !errors.Is(err, ErrShareNotAllowed) {
		t.Fatalf("err = %v, want ErrShareNotAllowed", err)
	}
}

func TestCreateFolderShareRootOnlyAndIdempotent(t *testing.T) {
	st := itemsTestStore(t)
	ctx := context.Background()
	owner := itemsTestUser(t, st, 0)
	shares := NewShares(st)

	// Non-root folder cannot be shared.
	makeItem(t, st, owner, "sub", "subjop", "", model.JopFolder, "parentjop")
	if _, err := shares.CreateFolderShare(ctx, owner, "subjop", ""); !errors.Is(err, ErrShareNotAllowed) {
		t.Fatalf("non-root share err = %v, want ErrShareNotAllowed", err)
	}

	// Missing folder is not found.
	if _, err := shares.CreateFolderShare(ctx, owner, "nope", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing folder err = %v, want ErrNotFound", err)
	}

	// Root folder shares, idempotently.
	makeItem(t, st, owner, "folder", "folderjop", "", model.JopFolder, "")
	s1, err := shares.CreateFolderShare(ctx, owner, "folderjop", "")
	if err != nil {
		t.Fatal(err)
	}
	s2, err := shares.CreateFolderShare(ctx, owner, "folderjop", "")
	if err != nil {
		t.Fatal(err)
	}
	if s1.ID != s2.ID {
		t.Fatal("re-sharing should return the existing share")
	}
}

// TestCreateFolderShareMasterKeyID covers master_key_id persistence:
// it's set on first creation, updated by a re-share carrying a new non-empty
// value, and never cleared by a re-share carrying an empty value.
func TestCreateFolderShareMasterKeyID(t *testing.T) {
	st := itemsTestStore(t)
	ctx := context.Background()
	owner := itemsTestUser(t, st, 0)
	shares := NewShares(st)
	makeItem(t, st, owner, "folder", "folderjop", "", model.JopFolder, "")

	s1, err := shares.CreateFolderShare(ctx, owner, "folderjop", "mk1")
	if err != nil {
		t.Fatal(err)
	}
	if s1.MasterKeyID != "mk1" {
		t.Fatalf("master_key_id = %q, want mk1", s1.MasterKeyID)
	}

	// Re-sharing with a different non-empty master_key_id updates it.
	s2, err := shares.CreateFolderShare(ctx, owner, "folderjop", "mk2")
	if err != nil {
		t.Fatal(err)
	}
	if s2.ID != s1.ID {
		t.Fatal("re-sharing should return the existing share")
	}
	if s2.MasterKeyID != "mk2" {
		t.Fatalf("master_key_id after update = %q, want mk2", s2.MasterKeyID)
	}

	// Re-sharing with an empty master_key_id does not clear the stored one.
	s3, err := shares.CreateFolderShare(ctx, owner, "folderjop", "")
	if err != nil {
		t.Fatal(err)
	}
	if s3.MasterKeyID != "mk2" {
		t.Fatalf("master_key_id after empty re-share = %q, want mk2 (unchanged)", s3.MasterKeyID)
	}

	// Persisted, not just in-memory: a fresh read reflects the same value.
	stored, err := st.Read().ShareByID(ctx, s1.ID)
	if err != nil || stored == nil {
		t.Fatalf("reload share: %v", err)
	}
	if stored.MasterKeyID != "mk2" {
		t.Fatalf("stored master_key_id = %q, want mk2", stored.MasterKeyID)
	}
}

func TestAddRecipientValidation(t *testing.T) {
	st := itemsTestStore(t)
	ctx := context.Background()
	owner := itemsTestUser(t, st, 0)
	other := itemsTestUser(t, st, 0)
	shares := NewShares(st)
	makeItem(t, st, owner, "folder", "folderjop", "", model.JopFolder, "")
	share, err := shares.CreateFolderShare(ctx, owner, "folderjop", "")
	if err != nil {
		t.Fatal(err)
	}

	// Non-owner cannot add recipients.
	if _, err := shares.AddRecipient(ctx, other, share.ID, "x@y.z", true, ""); !errors.Is(err, ErrForbidden) {
		t.Fatalf("non-owner add err = %v, want ErrForbidden", err)
	}
	// Unknown email is the specific unknown-recipient error, which still
	// matches ErrNotFound so the sync API keeps answering 404.
	if _, err := shares.AddRecipient(ctx, owner, share.ID, "nobody@nowhere", true, ""); !errors.Is(err, ErrUnknownRecipient) {
		t.Fatalf("unknown recipient err = %v, want ErrUnknownRecipient", err)
	}
	if _, err := shares.AddRecipient(ctx, owner, share.ID, "nobody@nowhere", true, ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown recipient err = %v, want ErrNotFound", err)
	}
	// Self-invite rejected.
	if _, err := shares.AddRecipient(ctx, owner, share.ID, owner.Email, true, ""); !errors.Is(err, ErrShareNotAllowed) {
		t.Fatalf("self invite err = %v, want ErrShareNotAllowed", err)
	}
	// Valid, then duplicate.
	if _, err := shares.AddRecipient(ctx, owner, share.ID, other.Email, true, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := shares.AddRecipient(ctx, owner, share.ID, other.Email, true, ""); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("duplicate err = %v, want ErrDuplicate", err)
	}
}

// TestAddRecipientInviteNotifier: the notifier fires exactly once per new
// invite, after the membership commits, and never on error or duplicate paths.
// AddRecipient with no notifier registered (the default) must not panic.
func TestAddRecipientInviteNotifier(t *testing.T) {
	st := itemsTestStore(t)
	ctx := context.Background()
	owner := itemsTestUser(t, st, 0)
	other := itemsTestUser(t, st, 0)
	shares := NewShares(st)
	makeItem(t, st, owner, "folder", "folderjop", "", model.JopFolder, "")
	share, err := shares.CreateFolderShare(ctx, owner, "folderjop", "")
	if err != nil {
		t.Fatal(err)
	}

	type call struct{ shareID, recipientEmail, inviterEmail string }
	var calls []call
	shares.SetInviteNotifier(func(shareID, recipientEmail, inviterEmail string) {
		calls = append(calls, call{shareID, recipientEmail, inviterEmail})
	})

	// Unknown email: no invite, no notification.
	if _, err := shares.AddRecipient(ctx, owner, share.ID, "nobody@nowhere", true, ""); !errors.Is(err, ErrUnknownRecipient) {
		t.Fatalf("unknown recipient err = %v, want ErrUnknownRecipient", err)
	}
	if len(calls) != 0 {
		t.Fatalf("notifier called %d times after failed invite, want 0", len(calls))
	}

	// Successful invite: exactly one call carrying the share, recipient, owner.
	if _, err := shares.AddRecipient(ctx, owner, share.ID, other.Email, true, ""); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 {
		t.Fatalf("notifier called %d times after invite, want 1", len(calls))
	}
	if got, want := calls[0], (call{share.ID, other.Email, owner.Email}); got != want {
		t.Fatalf("notifier args = %+v, want %+v", got, want)
	}

	// Duplicate invite: rejected, and no second notification.
	if _, err := shares.AddRecipient(ctx, owner, share.ID, other.Email, true, ""); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("duplicate err = %v, want ErrDuplicate", err)
	}
	if len(calls) != 1 {
		t.Fatalf("notifier called %d times after duplicate, want 1", len(calls))
	}

	// Unset notifier: a fresh service without one must not panic on invite.
	bare := NewShares(st)
	third := itemsTestUser(t, st, 0)
	if _, err := bare.AddRecipient(ctx, owner, share.ID, third.Email, true, ""); err != nil {
		t.Fatal(err)
	}
}

func TestUnshareRevokesAccess(t *testing.T) {
	st := itemsTestStore(t)
	ctx := context.Background()
	owner := itemsTestUser(t, st, 0)
	recipient := itemsTestUser(t, st, 0)
	shares := NewShares(st)

	share, items := acceptedFolderShare(t, st, owner, recipient, true, "n1")
	note := items[1]
	if !hasUserItem(t, st, recipient.ID, note.ID) {
		t.Fatal("precondition: recipient has the note")
	}

	before := countChangesForUser(t, st, recipient.ID, model.ChangeDelete)
	if err := shares.DeleteShare(ctx, owner, share.ID); err != nil {
		t.Fatal(err)
	}

	if hasUserItem(t, st, recipient.ID, note.ID) {
		t.Fatal("unshare should revoke recipient access")
	}
	if !hasUserItem(t, st, owner.ID, note.ID) {
		t.Fatal("owner retains access after unshare")
	}
	if countChangesForUser(t, st, recipient.ID, model.ChangeDelete) <= before {
		t.Fatal("unshare recorded no delete change for recipient")
	}
	// Membership and share rows are gone.
	if su, _ := st.Read().ShareUserByShareAndUser(ctx, share.ID, recipient.ID); su != nil {
		t.Fatal("membership should be deleted")
	}
	if sh, _ := st.Read().ShareByID(ctx, share.ID); sh != nil {
		t.Fatal("share row should be deleted")
	}
}

func TestLeaveRevokesOwnAccess(t *testing.T) {
	st := itemsTestStore(t)
	ctx := context.Background()
	owner := itemsTestUser(t, st, 0)
	recipient := itemsTestUser(t, st, 0)
	shares := NewShares(st)

	share, items := acceptedFolderShare(t, st, owner, recipient, true, "n1")
	note := items[1]
	su, err := st.Read().ShareUserByShareAndUser(ctx, share.ID, recipient.ID)
	if err != nil || su == nil {
		t.Fatal("membership lookup failed")
	}

	before := countChangesForUser(t, st, recipient.ID, model.ChangeDelete)
	if err := shares.Leave(ctx, recipient, su.ID); err != nil {
		t.Fatal(err)
	}
	if hasUserItem(t, st, recipient.ID, note.ID) {
		t.Fatal("leave should revoke the recipient's access")
	}
	if !hasUserItem(t, st, owner.ID, note.ID) {
		t.Fatal("owner keeps access after a recipient leaves")
	}
	if countChangesForUser(t, st, recipient.ID, model.ChangeDelete) <= before {
		t.Fatal("leave recorded no delete change")
	}
	if got, _ := st.Read().ShareUserByID(ctx, su.ID); got != nil {
		t.Fatal("membership should be deleted after leaving")
	}
}

func TestRemoveShareUserAuthorization(t *testing.T) {
	st := itemsTestStore(t)
	ctx := context.Background()
	owner := itemsTestUser(t, st, 0)
	recipient := itemsTestUser(t, st, 0)
	stranger := itemsTestUser(t, st, 0)
	shares := NewShares(st)

	share, _ := acceptedFolderShare(t, st, owner, recipient, true, "n1")
	su, _ := st.Read().ShareUserByShareAndUser(ctx, share.ID, recipient.ID)

	// A stranger cannot remove the membership.
	if err := shares.RemoveShareUser(ctx, stranger, su.ID); !errors.Is(err, ErrForbidden) {
		t.Fatalf("stranger remove err = %v, want ErrForbidden", err)
	}
	// The owner can (remove-recipient path).
	if err := shares.RemoveShareUser(ctx, owner, su.ID); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.Read().ShareUserByID(ctx, su.ID); got != nil {
		t.Fatal("owner remove should delete the membership")
	}
}

func TestPublicKeyForEmail(t *testing.T) {
	st := itemsTestStore(t)
	ctx := context.Background()
	owner := itemsTestUser(t, st, 0)
	other := itemsTestUser(t, st, 0)
	shares := NewShares(st)

	// info.json with a ppk: id/keySize/publicKey, per the ppk.value shape the
	// client itself writes (services/e2ee/ppk/ppk.js generateKeyPairWithAlgorithm).
	const ppkID = "abcdefghijklmnopqrstuvwxyz012345" // 32-char nanoid-shaped id
	info := []byte(`{"version":3,"ppk":{"value":{"id":"` + ppkID + `","keySize":2048,"publicKey":"-----BEGIN PUBLIC KEY-----\nFAKE\n-----END PUBLIC KEY-----"}}}`)
	mustWriteSvc(t, st, func(q store.Q) error {
		it := &model.Item{ID: model.NewID(), UserID: owner.ID, Name: "info.json",
			Content: info, ContentSize: int64(len(info)), CreatedTime: 1, UpdatedTime: 1}
		if err := q.CreateItem(ctx, it); err != nil {
			return err
		}
		_, err := q.CreateUserItem(ctx, owner.ID, it.ID, 1)
		return err
	})

	ppk, err := shares.PublicKeyForEmail(ctx, owner.Email)
	if err != nil {
		t.Fatal(err)
	}
	// The response's id must be the ppk's own id (not the account id) since
	// the client stamps it into the sealed master-key JSON as ppkId and the
	// recipient's client refuses to unseal on a mismatch.
	if ppk.UserID != owner.ID {
		t.Fatalf("got userID=%q, want %q", ppk.UserID, owner.ID)
	}
	if ppk.PpkID != ppkID {
		t.Fatalf("got ppkID=%q, want %q", ppk.PpkID, ppkID)
	}
	if ppk.KeySize != 2048 {
		t.Fatalf("got keySize=%d, want 2048", ppk.KeySize)
	}
	if ppk.PublicKey != "-----BEGIN PUBLIC KEY-----\nFAKE\n-----END PUBLIC KEY-----" {
		t.Fatalf("got publicKey=%q", ppk.PublicKey)
	}

	// User with no info.json/ppk: today's empty best-effort behavior.
	empty, err := shares.PublicKeyForEmail(ctx, other.Email)
	if err != nil {
		t.Fatal(err)
	}
	if empty.UserID != other.ID {
		t.Fatalf("got userID=%q, want %q", empty.UserID, other.ID)
	}
	if empty.PpkID != "" || empty.PublicKey != "" || empty.KeySize != 0 {
		t.Fatalf("got non-empty ppk for user without one: %+v", empty)
	}

	// Unknown email returns empty fields (anti-enumeration; same as no-ppk).
	nobody, err := shares.PublicKeyForEmail(ctx, "no@one.here")
	if err != nil {
		t.Fatal(err)
	}
	if nobody.UserID != "" || nobody.PpkID != "" || nobody.PublicKey != "" {
		t.Fatalf("unknown email must look empty: %+v", nobody)
	}
}

// A share recipient can READ the owner's items, and ItemByJopID resolves them
// through the user_items access join. Sharing and publishing must nonetheless
// be owner-only: the three tests below pin that boundary.

func TestRecipientCannotPublishOwnersNote(t *testing.T) {
	st := itemsTestStore(t)
	ctx := context.Background()
	owner := itemsTestUser(t, st, 0)
	recipient := itemsTestUser(t, st, 0)
	shares := NewShares(st)

	// Read-only membership: the weakest role there is.
	acceptedFolderShare(t, st, owner, recipient, false, "n1")

	if _, err := shares.PublishNote(ctx, recipient, "notejopn1", "", 0, false, true); !errors.Is(err, ErrForbidden) {
		t.Fatalf("recipient publishing the owner's note: err = %v, want ErrForbidden", err)
	}
	// No share row was created, so nothing is exposed publicly.
	if sh, _ := st.Read().ShareByNote(ctx, recipient.ID, "notejopn1"); sh != nil {
		t.Fatal("a publish share was created for a non-owner")
	}
	// The owner is still able to publish their own note.
	if _, err := shares.PublishNote(ctx, owner, "notejopn1", "", 0, false, true); err != nil {
		t.Fatalf("owner publishing their own note: %v", err)
	}
}

func TestRecipientCannotShareOwnersFolder(t *testing.T) {
	st := itemsTestStore(t)
	ctx := context.Background()
	owner := itemsTestUser(t, st, 0)
	recipient := itemsTestUser(t, st, 0)
	shares := NewShares(st)

	// can_write is deliberately true here: even a full collaborator may not
	// create a rival share over the owner's folder (which would survive the
	// owner's unshare, since revocation matches on the owner's share id).
	acceptedFolderShare(t, st, owner, recipient, true, "n1")

	if _, err := shares.CreateFolderShare(ctx, recipient, "folderjop", ""); !errors.Is(err, ErrForbidden) {
		t.Fatalf("recipient sharing the owner's folder: err = %v, want ErrForbidden", err)
	}
	if sh, _ := st.Read().ShareByFolder(ctx, recipient.ID, "folderjop"); sh != nil {
		t.Fatal("a folder share was created for a non-owner")
	}
}

func TestRecipientCannotReparentOwnersItemIntoOwnShare(t *testing.T) {
	st := itemsTestStore(t)
	ctx := context.Background()
	owner := itemsTestUser(t, st, 0)
	recipient := itemsTestUser(t, st, 0)
	shares := NewShares(st)
	items := NewItems(st, 0)

	// Recipient holds write access to the owner's note "n1".
	_, shared := acceptedFolderShare(t, st, owner, recipient, true, "n1")
	note := shared[1]

	// Recipient owns a separate root folder and shares it — legitimately.
	makeItem(t, st, recipient, "bobfolder", "bobfolderjop", "", model.JopFolder, "")
	bobShare, err := shares.CreateFolderShare(ctx, recipient, "bobfolderjop", "")
	if err != nil {
		t.Fatal(err)
	}

	// Moving the OWNER's item into the recipient's own share would let the
	// recipient fan it out to third parties of their choosing.
	_, err = items.Save(ctx, recipient, note.Name, []byte("body2"), bobShare.ID)
	if !errors.Is(err, ErrReadOnlyItem) {
		t.Fatalf("re-parenting the owner's item: err = %v, want ErrReadOnlyItem", err)
	}
	got, err := st.Read().ItemByName(ctx, owner.ID, note.Name)
	if err != nil || got == nil {
		t.Fatalf("re-read owner item: %v", err)
	}
	if got.JopShareID == bobShare.ID {
		t.Fatal("item was re-parented into the recipient's share")
	}

	// The recipient may still edit the item in place, and the owner may still
	// move their own item between their own shares.
	if _, err := items.Save(ctx, recipient, note.Name, []byte("body3"), got.JopShareID); err != nil {
		t.Fatalf("in-place edit by a write-capable recipient: %v", err)
	}
}

func TestSetRecipientCanWrite(t *testing.T) {
	st := itemsTestStore(t)
	ctx := context.Background()
	owner := itemsTestUser(t, st, 0)
	recipient := itemsTestUser(t, st, 0)
	stranger := itemsTestUser(t, st, 0)
	shares := NewShares(st)

	share, _ := acceptedFolderShare(t, st, owner, recipient, false, "n1")
	su, _ := st.Read().ShareUserByShareAndUser(ctx, share.ID, recipient.ID)

	// The recipient cannot change their own access.
	if err := shares.SetRecipientCanWrite(ctx, recipient, su.ID, true); !errors.Is(err, ErrForbidden) {
		t.Fatalf("recipient flip err = %v, want ErrForbidden", err)
	}
	// Neither can an unrelated third user.
	if err := shares.SetRecipientCanWrite(ctx, stranger, su.ID, true); !errors.Is(err, ErrForbidden) {
		t.Fatalf("stranger flip err = %v, want ErrForbidden", err)
	}
	// An unknown membership is not found.
	if err := shares.SetRecipientCanWrite(ctx, owner, "nope", true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown membership err = %v, want ErrNotFound", err)
	}
	// The owner's flip persists.
	if err := shares.SetRecipientCanWrite(ctx, owner, su.ID, true); err != nil {
		t.Fatal(err)
	}
	got, _ := st.Read().ShareUserByID(ctx, su.ID)
	if got == nil || !got.CanWrite {
		t.Fatalf("can_write flip not persisted: %+v", got)
	}
}

// TestSetRecipientCanWriteRevokeEnforced: after the owner flips a writable
// recipient to read-only, the recipient's next item write is rejected.
func TestSetRecipientCanWriteRevokeEnforced(t *testing.T) {
	st := itemsTestStore(t)
	ctx := context.Background()
	owner := itemsTestUser(t, st, 0)
	recipient := itemsTestUser(t, st, 0)
	shares := NewShares(st)

	share, _ := acceptedFolderShare(t, st, owner, recipient, true, "n1")
	items := NewItems(st, 0)
	// Precondition: the write-capable recipient can edit the shared note.
	if _, err := items.Save(ctx, recipient, "n1", []byte("edit"), share.ID); err != nil {
		t.Fatalf("writable save failed: %v", err)
	}

	su, _ := st.Read().ShareUserByShareAndUser(ctx, share.ID, recipient.ID)
	if err := shares.SetRecipientCanWrite(ctx, owner, su.ID, false); err != nil {
		t.Fatal(err)
	}
	if _, err := items.Save(ctx, recipient, "n1", []byte("edit2"), share.ID); !errors.Is(err, ErrReadOnlyItem) {
		t.Fatalf("post-revoke save err = %v, want ErrReadOnlyItem", err)
	}
}
