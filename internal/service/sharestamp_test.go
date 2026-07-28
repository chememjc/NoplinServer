package service

import (
	"bytes"
	"context"
	"testing"
	"time"

	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/serial"
	"curtisanalytical.com/noplin/internal/store"
)

// Tests for server-side share stamping (sharestamp.go): the server performs
// the desktop client's stamping step itself so web-only sharing is
// self-sufficient. Fixtures here are deliberately UNstamped serialized items
// created through the normal Items.Save write path — the point under test is
// that CreateFolderShare/DeleteShare stamp and unstamp them server-side
// (unlike acceptedFolderShare in sharesync_test.go, whose fixtures arrive
// pre-stamped as if a real client had synced).

const (
	stampOldCreated = "2023-11-14T22:13:20.000Z"
	stampOldUpdated = "2023-11-14T23:13:20.000Z"
	// stampCipherText mimics the serialized encryption_cipher_text value of an
	// E2EE item (opaque base64; content is irrelevant, byte-stability is not).
	stampCipherText = "SSJlNCFmYWtlLWNpcGhlcnRleHQtZm9yLXRlc3QtZml4dHVyZS1wdXJwb3Nlcy1vbmx5ISNlNCI="
)

// stampFolderContent builds an unstamped serialized folder (type_ 2).
func stampFolderContent(jopID, parentID string) []byte {
	return []byte("A folder\n\n" +
		"id: " + jopID + "\n" +
		"created_time: " + stampOldCreated + "\n" +
		"updated_time: " + stampOldUpdated + "\n" +
		"parent_id: " + parentID + "\n" +
		"is_shared: 0\n" +
		"share_id: \n" +
		"type_: 2")
}

// stampNoteContent builds a serialized note (type_ 1) carrying shareID (""
// for unstamped).
func stampNoteContent(jopID, parentID, shareID, body string) []byte {
	isShared := "0"
	if shareID != "" {
		isShared = "1"
	}
	s := "A note\n\n"
	if body != "" {
		s += body + "\n\n"
	}
	s += "id: " + jopID + "\n" +
		"parent_id: " + parentID + "\n" +
		"created_time: " + stampOldCreated + "\n" +
		"updated_time: " + stampOldUpdated + "\n" +
		"is_shared: " + isShared + "\n" +
		"share_id: " + shareID + "\n" +
		"type_: 1"
	return []byte(s)
}

// stampResourceContent builds an unstamped serialized resource metadata item
// (type_ 4).
func stampResourceContent(jopID string) []byte {
	return []byte("photo.jpg\n\n" +
		"id: " + jopID + "\n" +
		"mime: image/jpeg\n" +
		"created_time: " + stampOldCreated + "\n" +
		"updated_time: " + stampOldUpdated + "\n" +
		"is_shared: 0\n" +
		"share_id: \n" +
		"type_: 4")
}

// stampE2EENoteContent builds an E2EE note in serializeForSync's reduced
// form: no title/body blocks, and a plaintext props tail restricted to the
// keep-list (id, parent_id, share_id, updated_time, type_) plus the two
// encryption props. Notably there is NO is_shared prop — stamping must not
// introduce one (see testdata/FORMAT.md §6).
func stampE2EENoteContent(jopID, parentID string) []byte {
	return []byte("id: " + jopID + "\n" +
		"parent_id: " + parentID + "\n" +
		"share_id: \n" +
		"updated_time: " + stampOldUpdated + "\n" +
		"encryption_cipher_text: " + stampCipherText + "\n" +
		"encryption_applied: 1\n" +
		"type_: 1")
}

// stampWorld is the shared-subtree fixture: owner with root folder F,
// subfolder S under F, note N1 in F referencing a resource by ":/<id>", note
// N2 in S, the resource metadata item, and the raw resource blob — all
// created unstamped via the normal write path, with Shares wired to Items so
// share create/delete performs server-side stamping.
type stampWorld struct {
	st     store.Store
	items  *Items
	shares *Shares
	owner  *model.User
	folder string // jop ids
	sub    string
	note1  string
	note2  string
	res    string
	blob   []byte
}

func newStampWorld(t *testing.T) *stampWorld {
	t.Helper()
	st := itemsTestStore(t)
	w := &stampWorld{
		st: st, items: NewItems(st, 0), shares: NewShares(st),
		owner:  itemsTestUser(t, st, 0),
		folder: model.NewID(), sub: model.NewID(),
		note1: model.NewID(), note2: model.NewID(), res: model.NewID(),
		blob: []byte("\x89PNG-ish raw resource bytes, not a serialized item"),
	}
	w.shares.SetItems(w.items)
	ctx := context.Background()
	save := func(name string, content []byte) {
		t.Helper()
		if _, err := w.items.Save(ctx, w.owner, name, content, ""); err != nil {
			t.Fatalf("save %s: %v", name, err)
		}
	}
	save(w.folder+".md", stampFolderContent(w.folder, ""))
	save(w.sub+".md", stampFolderContent(w.sub, w.folder))
	save(w.note1+".md", stampNoteContent(w.note1, w.folder, "", "See ![photo](:/"+w.res+") inline."))
	save(w.note2+".md", stampNoteContent(w.note2, w.sub, "", "plain body"))
	save(w.res+".md", stampResourceContent(w.res))
	save(".resource/"+w.res, w.blob)
	return w
}

// mdItems returns the jop ids of every serialized (.md) item in the subtree.
func (w *stampWorld) mdItems() []string {
	return []string{w.folder, w.sub, w.note1, w.note2, w.res}
}

// shareAndAccept creates the folder share (stamping the subtree) and runs a
// recipient through invite + accept.
func (w *stampWorld) shareAndAccept(t *testing.T) (*model.Share, *model.User) {
	t.Helper()
	ctx := context.Background()
	share, err := w.shares.CreateFolderShare(ctx, w.owner, w.folder, "")
	if err != nil {
		t.Fatal(err)
	}
	recipient := itemsTestUser(t, w.st, 0)
	su, err := w.shares.AddRecipient(ctx, w.owner, share.ID, recipient.Email, true, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := w.shares.Respond(ctx, recipient, su.ID, true); err != nil {
		t.Fatal(err)
	}
	return share, recipient
}

func readOwnedItem(t *testing.T, st store.Store, userID, name string) *model.Item {
	t.Helper()
	it, err := st.Read().ItemByName(context.Background(), userID, name)
	if err != nil {
		t.Fatal(err)
	}
	if it == nil {
		t.Fatalf("item %s not found", name)
	}
	return it
}

// assertStampState checks both layers of a stamp: the indexed jop_share_id
// column and the serialized share_id prop. Returns the parsed doc for further
// prop assertions.
func assertStampState(t *testing.T, st store.Store, owner *model.User, name, wantShareID string) *serial.Doc {
	t.Helper()
	it := readOwnedItem(t, st, owner.ID, name)
	if it.JopShareID != wantShareID {
		t.Errorf("%s: jop_share_id = %q, want %q", name, it.JopShareID, wantShareID)
	}
	doc, err := serial.ParseDoc(it.Content)
	if err != nil {
		t.Fatalf("%s: reparse stamped content: %v", name, err)
	}
	if got, _ := doc.GetProp("share_id"); got != wantShareID {
		t.Errorf("%s: serialized share_id = %q, want %q", name, got, wantShareID)
	}
	return doc
}

func TestCreateFolderShareStampsSubtree(t *testing.T) {
	w := newStampWorld(t)
	ctx := context.Background()

	share, err := w.shares.CreateFolderShare(ctx, w.owner, w.folder, "")
	if err != nil {
		t.Fatal(err)
	}

	oldMs, err := serial.ParseTime(stampOldUpdated)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range w.mdItems() {
		doc := assertStampState(t, w.st, w.owner, id+".md", share.ID)
		if got, _ := doc.GetProp("is_shared"); got != "1" {
			t.Errorf("%s: is_shared = %q, want 1", id, got)
		}
		ut, ok := doc.GetProp("updated_time")
		if !ok {
			t.Fatalf("%s: updated_time prop missing after stamp", id)
		}
		ms, err := serial.ParseTime(ut)
		if err != nil {
			t.Fatalf("%s: bad stamped updated_time %q: %v", id, ut, err)
		}
		if ms <= oldMs {
			t.Errorf("%s: updated_time %q did not advance past %q", id, ut, stampOldUpdated)
		}
	}

	// The raw blob is stamped via Save's shareID parameter only: column set,
	// content bytes untouched.
	blob := readOwnedItem(t, w.st, w.owner.ID, ".resource/"+w.res)
	if blob.JopShareID != share.ID {
		t.Errorf("blob jop_share_id = %q, want %q", blob.JopShareID, share.ID)
	}
	if !bytes.Equal(blob.Content, w.blob) {
		t.Error("blob content changed during stamping")
	}
}

func TestShareAcceptGrantsWithoutClientSync(t *testing.T) {
	w := newStampWorld(t)
	ctx := context.Background()

	_, recipient := w.shareAndAccept(t)

	// No client ever synced, yet accepting grants access to the whole
	// subtree: access-scoped reads as the recipient resolve every item.
	for _, id := range w.mdItems() {
		got, err := w.st.Read().ItemByJopID(ctx, recipient.ID, id)
		if err != nil {
			t.Fatal(err)
		}
		if got == nil {
			t.Errorf("recipient cannot see item %s after accept", id)
		}
	}
	blob, err := w.st.Read().ItemByName(ctx, recipient.ID, ".resource/"+w.res)
	if err != nil {
		t.Fatal(err)
	}
	if blob == nil {
		t.Error("recipient cannot see the resource blob after accept")
	}
}

func TestReShareRepairsPartialStamp(t *testing.T) {
	w := newStampWorld(t)
	ctx := context.Background()

	share, err := w.shares.CreateFolderShare(ctx, w.owner, w.folder, "")
	if err != nil {
		t.Fatal(err)
	}

	// Simulate a partial stamping failure: strip note1's stamp out of band
	// (both the serialized prop and the indexed column).
	it := readOwnedItem(t, w.st, w.owner.ID, w.note1+".md")
	doc, err := serial.ParseDoc(it.Content)
	if err != nil {
		t.Fatal(err)
	}
	doc.SetProp("share_id", "")
	doc.SetProp("is_shared", "0")
	it.Content = doc.Bytes()
	it.ContentSize = int64(len(it.Content))
	it.JopShareID = ""
	mustWriteSvc(t, w.st, func(q store.Q) error { return q.UpdateItem(ctx, it) })
	assertStampState(t, w.st, w.owner, w.note1+".md", "") // precondition

	// Idempotent re-share returns the same share and re-stamps the stray.
	share2, err := w.shares.CreateFolderShare(ctx, w.owner, w.folder, "")
	if err != nil {
		t.Fatal(err)
	}
	if share2.ID != share.ID {
		t.Fatalf("re-share created a new share %s, want %s", share2.ID, share.ID)
	}
	doc2 := assertStampState(t, w.st, w.owner, w.note1+".md", share.ID)
	if got, _ := doc2.GetProp("is_shared"); got != "1" {
		t.Errorf("repaired note is_shared = %q, want 1", got)
	}
}

func TestDeleteShareUnstamps(t *testing.T) {
	w := newStampWorld(t)
	ctx := context.Background()

	share, recipient := w.shareAndAccept(t)
	if err := w.shares.DeleteShare(ctx, w.owner, share.ID); err != nil {
		t.Fatal(err)
	}

	for _, id := range w.mdItems() {
		doc := assertStampState(t, w.st, w.owner, id+".md", "")
		if got, _ := doc.GetProp("is_shared"); got != "0" {
			t.Errorf("%s: is_shared after unshare = %q, want 0", id, got)
		}
	}

	// Blob: column cleared, bytes still identical.
	blob := readOwnedItem(t, w.st, w.owner.ID, ".resource/"+w.res)
	if blob.JopShareID != "" {
		t.Errorf("blob jop_share_id after unshare = %q, want empty", blob.JopShareID)
	}
	if !bytes.Equal(blob.Content, w.blob) {
		t.Error("blob content changed during unstamping")
	}

	// Recipient's access is gone: access-scoped reads all come back nil.
	for _, id := range w.mdItems() {
		got, err := w.st.Read().ItemByJopID(ctx, recipient.ID, id)
		if err != nil {
			t.Fatal(err)
		}
		if got != nil {
			t.Errorf("recipient still sees item %s after unshare", id)
		}
	}
	gotBlob, err := w.st.Read().ItemByName(ctx, recipient.ID, ".resource/"+w.res)
	if err != nil {
		t.Fatal(err)
	}
	if gotBlob != nil {
		t.Error("recipient still sees the resource blob after unshare")
	}
}

func TestStampSkipsEncryptedBodies(t *testing.T) {
	st := itemsTestStore(t)
	ctx := context.Background()
	owner := itemsTestUser(t, st, 0)
	items := NewItems(st, 0)
	shares := NewShares(st)
	shares.SetItems(items)

	folder, enote := model.NewID(), model.NewID()
	if _, err := items.Save(ctx, owner, folder+".md", stampFolderContent(folder, ""), ""); err != nil {
		t.Fatal(err)
	}
	e2eeContent := stampE2EENoteContent(enote, folder)
	if _, err := items.Save(ctx, owner, enote+".md", e2eeContent, ""); err != nil {
		t.Fatal(err)
	}
	origDoc, err := serial.ParseDoc(e2eeContent)
	if err != nil {
		t.Fatal(err)
	}

	share, err := shares.CreateFolderShare(ctx, owner, folder, "")
	if err != nil {
		t.Fatal(err)
	}

	// The E2EE note itself is stamped: share_id lives in the plaintext tail.
	doc := assertStampState(t, st, owner, enote+".md", share.ID)

	// The cipher text is untouched and encryption_applied unchanged.
	if got, _ := doc.GetProp("encryption_cipher_text"); got != stampCipherText {
		t.Errorf("encryption_cipher_text changed: %q", got)
	}
	if got, _ := doc.GetProp("encryption_applied"); got != "1" {
		t.Errorf("encryption_applied = %q, want 1", got)
	}
	// The reduced E2EE tail must not gain props it would never carry: no
	// is_shared, and no growth in the prop list at all.
	if _, ok := doc.GetProp("is_shared"); ok {
		t.Error("stamping added an is_shared prop to an E2EE reduced tail")
	}
	if got, want := len(doc.Props.List), len(origDoc.Props.List); got != want {
		t.Errorf("E2EE tail prop count changed: got %d, want %d", got, want)
	}
	// Still flagged encrypted in the index after the stamping re-save.
	if it := readOwnedItem(t, st, owner.ID, enote+".md"); !it.JopEncryptionApplied {
		t.Error("stamped E2EE note lost its encryption_applied index flag")
	}
}

func TestStampSurvivesFolderCycle(t *testing.T) {
	st := itemsTestStore(t)
	ctx := context.Background()
	owner := itemsTestUser(t, st, 0)
	items := NewItems(st, 0)
	// Shares deliberately NOT wired to Items: the share row is created without
	// auto-stamping so the walk can be invoked directly under a watchdog.
	shares := NewShares(st)

	root, a, b := model.NewID(), model.NewID(), model.NewID()
	for _, f := range []struct{ id, parent string }{{root, ""}, {a, root}, {b, a}} {
		if _, err := items.Save(ctx, owner, f.id+".md", stampFolderContent(f.id, f.parent), ""); err != nil {
			t.Fatal(err)
		}
	}
	share, err := shares.CreateFolderShare(ctx, owner, root, "")
	if err != nil {
		t.Fatal(err)
	}

	// Re-introduce folder A underneath B (a second item row carrying A's jop
	// id, which the store does not forbid): the downward walk now sees
	// root -> a -> b -> a, a cycle.
	makeItem(t, st, owner, model.NewID()+".md", a, "", model.JopFolder, b)

	done := make(chan error, 1)
	go func() { done <- items.StampFolderShare(ctx, owner, root, share.ID) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("StampFolderShare on a cyclic subtree: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("StampFolderShare did not terminate on a folder cycle")
	}
	for _, id := range []string{root, a, b} {
		assertStampState(t, st, owner, id+".md", share.ID)
	}
}

func TestNudgeFiresOnUnstamp(t *testing.T) {
	st := itemsTestStore(t)
	ctx := context.Background()
	owner := itemsTestUser(t, st, 0)
	items := NewItems(st, 0)
	nudge := make(chan struct{}, 1)
	items.SetShareSyncNudge(nudge)

	noteID := model.NewID()
	shareID := model.NewID() // no share row needed; the nudge is column-driven

	// Creating an item that carries a share id nudges (drain it).
	if _, err := items.Save(ctx, owner, noteID+".md", stampNoteContent(noteID, "", shareID, "body"), ""); err != nil {
		t.Fatal(err)
	}
	select {
	case <-nudge:
	default:
		t.Fatal("saving a shared item did not nudge the reconciler")
	}

	// Re-saving with the share id CLEARED must nudge too (prevShare was
	// non-empty): the reconciler has to promptly revoke the old audience.
	if _, err := items.Save(ctx, owner, noteID+".md", stampNoteContent(noteID, "", "", "body"), ""); err != nil {
		t.Fatal(err)
	}
	select {
	case <-nudge:
	default:
		t.Fatal("clearing an item's share id did not nudge the reconciler")
	}
}
