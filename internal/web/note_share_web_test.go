package web

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"curtisanalytical.com/noplin/internal/model"
)

// noteShareFixture: the primary user creates a note (with an embedded
// resource) plus a second private note, then shares the first with the admin
// account (read-only unless canWrite). Returns (noteID, privateID, resID,
// adminEnv, ownerCSRF).
func noteShareFixture(t *testing.T, e *testEnv, canWrite bool) (string, string, string, *testEnv, string) {
	t.Helper()
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Mine", token)
	resID := model.NewID()
	noteID := e.createNote(folderID, "Handout", "Hi ![p](:/"+resID+")", token)
	privateID := e.createNote(folderID, "Private", "secret text", token)
	seedResource(t, e, e.user, resID, "p.png", "image/png", []byte("NOTE-BLOB"))

	form := url.Values{"csrf": {token}, "email": {adminEmail}}
	if canWrite {
		form.Set("can_write", "1")
	}
	if resp := e.postForm("/notes/"+noteID+"/share_user", form); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("share_user = %d", resp.StatusCode)
	}

	adminUser, _ := e.st.Read().UserByEmail(context.Background(), adminEmail)
	adminEnv := &testEnv{t: t, srv: e.srv, st: e.st, items: e.items, shares: e.shares,
		client: e.publicClient(), userID: adminUser.ID, user: adminUser, handler: e.handler}
	adminEnv.login(adminEmail, adminPass)
	return noteID, privateID, resID, adminEnv, token
}

// TestNoteShareRecipientAccess: the recipient reads exactly the shared note —
// with its referenced resource — and nothing else of the owner's.
func TestNoteShareRecipientAccess(t *testing.T) {
	e := newTestEnv(t)
	noteID, privateID, resID, adminEnv, _ := noteShareFixture(t, e, false)

	resp, body := adminEnv.get("/notes/" + noteID)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "Handout") {
		t.Fatalf("recipient view = %d:\n%s", resp.StatusCode, body)
	}
	if !strings.Contains(body, "Shared with you by "+userEmail) {
		t.Fatal("shared-view badge missing")
	}
	// Owner-only chrome is absent for a read-only recipient.
	for _, forbidden := range []string{"/notes/" + noteID + "/edit", "/notes/" + noteID + "/delete", "sharepanel"} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("read-only shared view leaked owner control %q:\n%s", forbidden, body)
		}
	}
	// Referenced resource streams; the owner's private note (and an
	// unreferenced probe) stay 404.
	resp, rbody := adminEnv.get("/resources/" + resID)
	if resp.StatusCode != http.StatusOK || rbody != "NOTE-BLOB" {
		t.Fatalf("shared resource = %d %q", resp.StatusCode, rbody)
	}
	if resp, _ := adminEnv.get("/notes/" + privateID); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unshared note = %d, want 404", resp.StatusCode)
	}
}

// TestNoteShareReadOnlyCannotWrite: without can_write the edit surface does
// not exist, and a forged save changes nothing.
func TestNoteShareReadOnlyCannotWrite(t *testing.T) {
	e := newTestEnv(t)
	noteID, _, _, adminEnv, ownerToken := noteShareFixture(t, e, false)

	if resp, _ := adminEnv.get("/notes/" + noteID + "/edit"); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("read-only edit page = %d, want 404", resp.StatusCode)
	}
	aToken := adminEnv.csrf()
	if resp := adminEnv.postForm("/notes/"+noteID, url.Values{
		"csrf": {aToken}, "title": {"Handout"}, "body": {"defaced"}}); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("read-only save = %d, want 404", resp.StatusCode)
	}
	it, _ := e.st.Read().ItemByJopID(context.Background(), e.userID, noteID)
	if strings.Contains(string(it.Content), "defaced") {
		t.Fatal("read-only recipient must not write")
	}

	// The owner flips access from the note panel; editing starts working and
	// the write lands as the owner (content changes, ownership stays).
	_, sur, _ := e.st.Read().NoteShareForViewer(context.Background(), adminEnv.userID, noteID)
	if resp := e.postForm("/share_users/"+sur.ID+"/access", url.Values{
		"csrf": {ownerToken}, "can_write": {"1"}, "back": {"/notes/" + noteID + "?sharing=1"}}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("access flip = %d", resp.StatusCode)
	}
	if resp := adminEnv.postForm("/notes/"+noteID, url.Values{
		"csrf": {aToken}, "title": {"Handout"}, "body": {"edited by recipient"}}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("writable save = %d", resp.StatusCode)
	}
	it, _ = e.st.Read().ItemByJopID(context.Background(), e.userID, noteID)
	if !strings.Contains(string(it.Content), "edited by recipient") {
		t.Fatal("writable recipient's save should land")
	}
	if it.UserID != e.userID {
		t.Fatal("the note must remain the owner's item")
	}
}

// TestNoteShareRevocationWeb: remove and leave both end access immediately.
func TestNoteShareRevocationWeb(t *testing.T) {
	e := newTestEnv(t)
	noteID, _, _, adminEnv, ownerToken := noteShareFixture(t, e, false)
	ctx := context.Background()

	_, su, _ := e.st.Read().NoteShareForViewer(ctx, adminEnv.userID, noteID)
	if resp := e.postForm("/share_users/"+su.ID+"/remove", url.Values{
		"csrf": {ownerToken}, "back": {"/notes/" + noteID + "?sharing=1"}}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("remove = %d", resp.StatusCode)
	}
	if resp, _ := adminEnv.get("/notes/" + noteID); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("post-removal view = %d, want 404", resp.StatusCode)
	}
	// The empty share row was reaped.
	if sh, _, _ := e.shares.NoteUserShare(ctx, e.user, noteID); sh != nil {
		t.Fatal("empty note-user share should be reaped")
	}

	// Share again; the recipient leaves themselves.
	if resp := e.postForm("/notes/"+noteID+"/share_user", url.Values{
		"csrf": {ownerToken}, "email": {adminEmail}}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("re-share = %d", resp.StatusCode)
	}
	_, su2, _ := e.st.Read().NoteShareForViewer(ctx, adminEnv.userID, noteID)
	aToken := adminEnv.csrf()
	if resp := adminEnv.postForm("/share_users/"+su2.ID+"/leave", url.Values{
		"csrf": {aToken}, "back": {"/notebooks"}}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("leave = %d", resp.StatusCode)
	}
	if resp, _ := adminEnv.get("/notes/" + noteID); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("post-leave view = %d, want 404", resp.StatusCode)
	}
}

// TestNoteShareHostileTitleEscaped: a script-bearing title renders inert for
// the recipient (html/template escaping, pinned deliberately).
func TestNoteShareHostileTitleEscaped(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Mine", token)
	noteID := e.createNote(folderID, `<script>alert(1)</script>`, "body", token)
	if resp := e.postForm("/notes/"+noteID+"/share_user", url.Values{
		"csrf": {token}, "email": {adminEmail}}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("share = %d", resp.StatusCode)
	}
	adminUser, _ := e.st.Read().UserByEmail(context.Background(), adminEmail)
	adminEnv := &testEnv{t: t, srv: e.srv, st: e.st, items: e.items, shares: e.shares,
		client: e.publicClient(), userID: adminUser.ID, user: adminUser, handler: e.handler}
	adminEnv.login(adminEmail, adminPass)
	_, body := adminEnv.get("/notes/" + noteID)
	if strings.Contains(body, "<script>alert(1)</script>") {
		t.Fatal("hostile title must be escaped")
	}
	if !strings.Contains(body, "&lt;script&gt;") {
		t.Fatalf("escaped title should render as text:\n%s", body)
	}
}

// TestNoteShareNotificationEmail: the recipient is emailed when SMTP is on,
// with the fixed subject and the note link in the body.
func TestNoteShareNotificationEmail(t *testing.T) {
	e, fake, _ := smtpTestEnv(t) // logged in as admin; re-login as the user
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Mine", token)
	noteID := e.createNote(folderID, "Memo", "body", token)
	if resp := e.postForm("/notes/"+noteID+"/share_user", url.Values{
		"csrf": {token}, "email": {adminEmail}}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("share = %d", resp.StatusCode)
	}
	e.handler.waitBackground()
	sends := fake.getSends()
	if len(sends) != 1 || sends[0].to != adminEmail {
		t.Fatalf("sends = %+v, want one notice to the recipient", sends)
	}
	if !strings.Contains(sends[0].subject, "A note was shared with you") {
		t.Fatalf("subject = %q", sends[0].subject)
	}
	if !strings.Contains(sends[0].body, "/notes/"+noteID) {
		t.Fatal("notice should carry the note link")
	}
}
