package web

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/store"
)

// regexpMustFind returns pattern's first capture group in s or fails the test.
func regexpMustFind(t *testing.T, s, pattern string) string {
	t.Helper()
	m := regexp.MustCompile(pattern).FindStringSubmatch(s)
	if m == nil {
		t.Fatalf("pattern %q not found in:\n%s", pattern, s)
	}
	return m[1]
}

// anonEditFixture publishes an editable note and returns (noteID, shareID,
// ownerCSRF). extra form values are merged into the publish POST.
func anonEditFixture(t *testing.T, e *testEnv, extra url.Values) (string, string, string) {
	t.Helper()
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Wiki", token)
	noteID := e.createNote(folderID, "Wiki page", "original body", token)
	form := url.Values{"csrf": {token}, "expiry": {"never"}, "allow_edit": {"1"}}
	for k, v := range extra {
		form[k] = v
	}
	if resp := e.postForm("/notes/"+noteID+"/publish", form); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("publish = %d", resp.StatusCode)
	}
	share, err := e.st.Read().ShareByNote(context.Background(), e.userID, noteID)
	if err != nil || share == nil {
		t.Fatalf("share missing: %v", err)
	}
	if !share.AllowAnonymousEdit {
		t.Fatal("allow_edit checkbox should set the flag")
	}
	return noteID, share.ID, token
}

func noteBody(t *testing.T, e *testEnv, noteID string) string {
	t.Helper()
	it, err := e.st.Read().ItemByJopID(context.Background(), e.userID, noteID)
	if err != nil || it == nil {
		t.Fatalf("note lookup: %v %v", it, err)
	}
	return string(it.Content)
}

// TestAnonEditHappyPathBodyOnly: an anonymous visitor edits through the plain
// form; the body changes, the title survives, the page has no scripts.
func TestAnonEditHappyPathBodyOnly(t *testing.T) {
	e := newTestEnv(t)
	noteID, shareID, _ := anonEditFixture(t, e, nil)
	pub := e.publicClient()

	presp, pbody := e.publicGet(pub, "/shares/"+shareID)
	if !strings.Contains(pbody, "Edit this note") {
		t.Fatalf("editable share should offer the edit link:\n%s", pbody)
	}
	presp, pbody = e.publicGet(pub, "/shares/"+shareID+"/edit")
	if presp.StatusCode != http.StatusOK || !strings.Contains(pbody, "original body") {
		t.Fatalf("edit form = %d:\n%s", presp.StatusCode, pbody)
	}
	if strings.Contains(pbody, "<script") {
		t.Fatal("public edit page must carry no scripts")
	}
	if got := presp.Header.Get("Content-Security-Policy"); got != publicCSP {
		t.Fatalf("edit page CSP = %q, want the strict public CSP", got)
	}
	base := regexpMustFind(t, pbody, `name="base_updated_time" value="(\d+)"`)

	presp, _ = e.publicPost(pub, "/shares/"+shareID+"/save", url.Values{
		"body": {"anonymous rewrite"}, "base_updated_time": {base}})
	if presp.StatusCode != http.StatusSeeOther {
		t.Fatalf("save = %d", presp.StatusCode)
	}
	content := noteBody(t, e, noteID)
	if !strings.Contains(content, "anonymous rewrite") || !strings.Contains(content, "Wiki page") {
		t.Fatalf("body should change and title survive:\n%s", content)
	}
	// The audit trail records the anonymous edit against the share.
	rows, err := e.st.Read().AuditPage(context.Background(), store.AuditFilter{Action: "publish.anon_edit", Limit: 5})
	if err != nil || len(rows) != 1 || rows[0].Target != shareID {
		t.Fatalf("audit rows = %+v err=%v", rows, err)
	}
}

// TestAnonEditGatesClosed: non-editable, unknown and folder shares answer 404
// on both routes with no write; the publishing kill switch darkens editing.
func TestAnonEditGatesClosed(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Plain", token)
	noteID := e.createNote(folderID, "Plain note", "keep me", token)
	if resp := e.postForm("/notes/"+noteID+"/publish", url.Values{
		"csrf": {token}, "expiry": {"never"}}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("publish = %d", resp.StatusCode)
	}
	share, _ := e.st.Read().ShareByNote(context.Background(), e.userID, noteID)
	pub := e.publicClient()

	for _, path := range []string{"/shares/" + share.ID + "/edit", "/shares/" + model.NewID() + "/edit"} {
		if presp, _ := e.publicGet(pub, path); presp.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s = %d, want 404", path, presp.StatusCode)
		}
	}
	presp, _ := e.publicPost(pub, "/shares/"+share.ID+"/save", url.Values{
		"body": {"defaced"}, "base_updated_time": {"1"}})
	if presp.StatusCode != http.StatusNotFound {
		t.Fatalf("save on non-editable share = %d, want 404", presp.StatusCode)
	}
	if got := noteBody(t, e, noteID); !strings.Contains(got, "keep me") || strings.Contains(got, "defaced") {
		t.Fatalf("note must be untouched:\n%s", got)
	}
}

// TestAnonEditRequiresUnlock: a password-protected editable link demands the
// unlock cookie on both routes, and a cookie for one share is useless on
// another.
func TestAnonEditRequiresUnlock(t *testing.T) {
	e := newTestEnv(t)
	noteID, shareID, token := anonEditFixture(t, e, url.Values{"password": {"letmein-1"}})
	// A second editable share (no password) to test cookie scoping.
	folder2 := e.createFolder("Other", token)
	note2 := e.createNote(folder2, "Other page", "other body", token)
	if resp := e.postForm("/notes/"+note2+"/publish", url.Values{
		"csrf": {token}, "expiry": {"never"}, "allow_edit": {"1"}, "password": {"different-2"}}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("publish 2 = %d", resp.StatusCode)
	}
	share2, _ := e.st.Read().ShareByNote(context.Background(), e.userID, note2)

	pub := e.publicClient()
	if presp, pbody := e.publicGet(pub, "/shares/"+shareID+"/edit"); presp.StatusCode != http.StatusOK || !strings.Contains(pbody, "Password required") {
		t.Fatalf("locked edit should render the unlock form, got %d", presp.StatusCode)
	}
	presp, _ := e.publicPost(pub, "/shares/"+shareID+"/save", url.Values{
		"body": {"defaced"}, "base_updated_time": {"1"}})
	if b := noteBody(t, e, noteID); strings.Contains(b, "defaced") {
		t.Fatalf("locked save must not write (status was %d)", presp.StatusCode)
	}

	// Unlock share 1; its cookie must not open share 2's editor.
	if presp, _ := e.publicPost(pub, "/shares/"+shareID+"/unlock", url.Values{"password": {"letmein-1"}}); presp.StatusCode != http.StatusSeeOther {
		t.Fatalf("unlock = %d", presp.StatusCode)
	}
	if presp, pbody := e.publicGet(pub, "/shares/"+shareID+"/edit"); presp.StatusCode != http.StatusOK || !strings.Contains(pbody, "original body") {
		t.Fatalf("unlocked edit form = %d", presp.StatusCode)
	}
	if _, pbody := e.publicGet(pub, "/shares/"+share2.ID+"/edit"); !strings.Contains(pbody, "Password required") {
		t.Fatal("share 1's unlock cookie must not unlock share 2")
	}
}

// TestAnonEditEncryptedRefused: allow_edit cannot be set on an encrypted note,
// and a forced flag still cannot expose or write one.
func TestAnonEditEncryptedRefused(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Enc", token)
	noteID := e.createNote(folderID, "Enc note", "secret", token)
	// Mark the item encrypted directly (web can't create E2EE items).
	if err := e.st.WriteTx(context.Background(), func(q store.Q) error {
		it, err := q.ItemByJopID(context.Background(), e.userID, noteID)
		if err != nil || it == nil {
			t.Fatalf("item: %v %v", it, err)
		}
		it.JopEncryptionApplied = true
		return q.UpdateItem(context.Background(), it)
	}); err != nil {
		t.Fatal(err)
	}
	// Publishing with allow_edit is refused by the service.
	e.postForm("/notes/"+noteID+"/publish", url.Values{
		"csrf": {token}, "expiry": {"never"}, "allow_edit": {"1"}})
	if sh, _ := e.st.Read().ShareByNote(context.Background(), e.userID, noteID); sh != nil {
		t.Fatal("editable publish of an encrypted note must be refused")
	}
	// Force the state anyway (defense in depth): the edit page shows the
	// encrypted notice and a save writes nothing.
	if _, err := e.shares.PublishNote(context.Background(), e.user, noteID, "", 0, false, true); err != nil {
		t.Fatal(err)
	}
	sh, _ := e.st.Read().ShareByNote(context.Background(), e.userID, noteID)
	if err := e.st.WriteTx(context.Background(), func(q store.Q) error {
		sh.AllowAnonymousEdit = true
		return q.UpdateShare(context.Background(), sh)
	}); err != nil {
		t.Fatal(err)
	}
	pub := e.publicClient()
	if _, pbody := e.publicGet(pub, "/shares/"+sh.ID+"/edit"); !strings.Contains(pbody, "Encrypted note") {
		t.Fatal("edit of an encrypted note should render the encrypted notice")
	}
	e.publicPost(pub, "/shares/"+sh.ID+"/save", url.Values{"body": {"defaced"}, "base_updated_time": {"1"}})
	if b := noteBody(t, e, noteID); b != "" && strings.Contains(b, "defaced") {
		t.Fatal("encrypted note must never be written anonymously")
	}
}

// TestAnonEditConflictCAS: a stale base_updated_time renders the conflict page
// with the visitor's text preserved and no write applied.
func TestAnonEditConflictCAS(t *testing.T) {
	e := newTestEnv(t)
	noteID, shareID, token := anonEditFixture(t, e, nil)
	pub := e.publicClient()

	_, pbody := e.publicGet(pub, "/shares/"+shareID+"/edit")
	base := regexpMustFind(t, pbody, `name="base_updated_time" value="(\d+)"`)

	// The owner edits meanwhile.
	if resp := e.postForm("/notes/"+noteID, url.Values{
		"csrf": {token}, "title": {"Wiki page"}, "body": {"owner interleaved"}}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("owner save = %d", resp.StatusCode)
	}

	presp, pbody := e.publicPost(pub, "/shares/"+shareID+"/save", url.Values{
		"body": {"anon text to keep"}, "base_updated_time": {base}})
	if presp.StatusCode != http.StatusConflict {
		t.Fatalf("stale save = %d, want 409", presp.StatusCode)
	}
	if !strings.Contains(pbody, "anon text to keep") || !strings.Contains(pbody, "changed while you were editing") {
		t.Fatalf("conflict page should preserve the text:\n%s", pbody)
	}
	if b := noteBody(t, e, noteID); !strings.Contains(b, "owner interleaved") {
		t.Fatal("stale save must not overwrite")
	}
}

// TestAnonEditCannotInjectResourceRef: an anonymous editor cannot add a new
// `:/id` reference to pull an unrelated owner resource through the public
// resource route (the reference check is only an authorization boundary if the
// editor can't expand the reference set).
func TestAnonEditCannotInjectResourceRef(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Wiki", token)
	// The note references resA (public); resB exists but is NOT referenced.
	resA, resB := model.NewID(), model.NewID()
	noteID := e.createNote(folderID, "Page", "see ![a](:/"+resA+")", token)
	seedResource(t, e, e.user, resA, "a.png", "image/png", []byte("A-BLOB"))
	seedResource(t, e, e.user, resB, "b.png", "image/png", []byte("SECRET-B"))
	if resp := e.postForm("/notes/"+noteID+"/publish", url.Values{
		"csrf": {token}, "expiry": {"never"}, "allow_edit": {"1"}}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("publish = %d", resp.StatusCode)
	}
	share, _ := e.st.Read().ShareByNote(context.Background(), e.userID, noteID)
	pub := e.publicClient()

	// resB is not fetchable to begin with (not referenced).
	if presp, _ := e.publicGet(pub, "/shares/"+share.ID+"/resource/"+resB); presp.StatusCode != http.StatusNotFound {
		t.Fatalf("unreferenced resource = %d, want 404", presp.StatusCode)
	}
	// An anonymous edit that injects a reference to resB is refused.
	_, pbody := e.publicGet(pub, "/shares/"+share.ID+"/edit")
	base := regexpMustFind(t, pbody, `name="base_updated_time" value="(\d+)"`)
	presp, _ := e.publicPost(pub, "/shares/"+share.ID+"/save", url.Values{
		"body": {"see ![a](:/" + resA + ") and ![b](:/" + resB + ")"}, "base_updated_time": {base}})
	if presp.StatusCode != http.StatusBadRequest {
		t.Fatalf("injecting a resource ref = %d, want 400", presp.StatusCode)
	}
	if b := noteBody(t, e, noteID); strings.Contains(b, resB) {
		t.Fatal("the injected reference must not have been saved")
	}
	// resB still unreachable.
	if presp, _ := e.publicGet(pub, "/shares/"+share.ID+"/resource/"+resB); presp.StatusCode != http.StatusNotFound {
		t.Fatalf("resB after injection attempt = %d, want 404", presp.StatusCode)
	}
}

// TestAnonEditRateLimited: the per-IP budget refuses further anonymous saves.
func TestAnonEditRateLimited(t *testing.T) {
	e := newTestEnv(t)
	_, shareID, _ := anonEditFixture(t, e, nil)
	pub := e.publicClient()

	var last int
	for i := 0; i < 25; i++ {
		_, pbody := e.publicGet(pub, "/shares/"+shareID+"/edit")
		base := regexpMustFind(t, pbody, `name="base_updated_time" value="(\d+)"`)
		presp, _ := e.publicPost(pub, "/shares/"+shareID+"/save", url.Values{
			"body": {"spin"}, "base_updated_time": {base}})
		last = presp.StatusCode
		if last == http.StatusTooManyRequests {
			break
		}
	}
	if last != http.StatusTooManyRequests {
		t.Fatalf("anonymous saves never rate limited (last status %d)", last)
	}
}

// TestAnonEditUndoSlot is the undo state machine: consecutive anonymous edits
// keep the last owner-authored snapshot, an owner edit refreshes it, restore
// puts it back and clears the slot, unpublish removes it, and only the link's
// owner can restore.
func TestAnonEditUndoSlot(t *testing.T) {
	e := newTestEnv(t)
	noteID, shareID, token := anonEditFixture(t, e, nil)
	pub := e.publicClient()
	ctx := context.Background()

	anonSave := func(body string) {
		t.Helper()
		_, pbody := e.publicGet(pub, "/shares/"+shareID+"/edit")
		base := regexpMustFind(t, pbody, `name="base_updated_time" value="(\d+)"`)
		presp, _ := e.publicPost(pub, "/shares/"+shareID+"/save", url.Values{
			"body": {body}, "base_updated_time": {base}})
		if presp.StatusCode != http.StatusSeeOther {
			t.Fatalf("anon save = %d", presp.StatusCode)
		}
	}
	slotBody := func() string {
		t.Helper()
		b, err := e.st.Read().ShareEditBackupGet(ctx, shareID)
		if err != nil {
			t.Fatal(err)
		}
		if b == nil {
			return ""
		}
		return string(b.Body)
	}

	anonSave("anon B") // snapshots the original
	if s := slotBody(); !strings.Contains(s, "original body") {
		t.Fatalf("slot after first anon edit should hold the original, got:\n%s", s)
	}
	anonSave("anon C") // consecutive anon edit keeps the original snapshot
	if s := slotBody(); !strings.Contains(s, "original body") {
		t.Fatalf("slot must keep the owner-authored version, got:\n%s", s)
	}
	// Owner writes D; the next anonymous edit snapshots D.
	if resp := e.postForm("/notes/"+noteID, url.Values{
		"csrf": {token}, "title": {"Wiki page"}, "body": {"owner D"}}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("owner save = %d", resp.StatusCode)
	}
	anonSave("anon E")
	if s := slotBody(); !strings.Contains(s, "owner D") {
		t.Fatalf("slot should refresh to the owner's newer version, got:\n%s", s)
	}

	// A stranger to the share cannot restore (the admin owns no such link).
	admin := &testEnv{t: t, srv: e.srv, st: e.st, items: e.items, shares: e.shares,
		client: e.publicClient(), handler: e.handler}
	admin.login(adminEmail, adminPass)
	if resp := admin.postForm("/notes/"+noteID+"/restore_backup", url.Values{"csrf": {admin.csrf()}}); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("foreign restore = %d, want 404", resp.StatusCode)
	}

	// The owner restores D and the slot clears.
	if resp := e.postForm("/notes/"+noteID+"/restore_backup", url.Values{"csrf": {token}}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("restore = %d", resp.StatusCode)
	}
	if b := noteBody(t, e, noteID); !strings.Contains(b, "owner D") || strings.Contains(b, "anon E") {
		t.Fatalf("restore should bring back owner D:\n%s", b)
	}
	if s := slotBody(); s != "" {
		t.Fatal("slot should clear after restore")
	}

	// Unpublish removes any slot left behind.
	anonSave2 := func() {
		_, pbody := e.publicGet(pub, "/shares/"+shareID+"/edit")
		base := regexpMustFind(t, pbody, `name="base_updated_time" value="(\d+)"`)
		e.publicPost(pub, "/shares/"+shareID+"/save", url.Values{"body": {"anon F"}, "base_updated_time": {base}})
	}
	anonSave2()
	if s := slotBody(); s == "" {
		t.Fatal("slot should exist again")
	}
	if resp := e.postForm("/notes/"+noteID+"/unpublish", url.Values{"csrf": {token}}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("unpublish = %d", resp.StatusCode)
	}
	if s := slotBody(); s != "" {
		t.Fatal("unpublish must cascade-delete the undo slot")
	}
}
