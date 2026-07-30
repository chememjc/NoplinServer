package web

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// shareNoteWithUser shares note jopID with the given account (type 100) and
// returns a second env logged in as that recipient. Type-100 memberships are
// created already-accepted, so no accept round-trip is needed.
func (e *testEnv) shareNoteWithUser(jopID, email, pass, ownerCSRF string, canWrite bool) *testEnv {
	e.t.Helper()
	form := url.Values{"csrf": {ownerCSRF}, "email": {email}}
	if canWrite {
		form.Set("can_write", "1")
	}
	resp := e.postForm("/notes/"+jopID+"/share_user", form)
	if resp.StatusCode != http.StatusSeeOther {
		e.t.Fatalf("share_user status %d", resp.StatusCode)
	}
	recip, err := e.st.Read().UserByEmail(context.Background(), email)
	if err != nil || recip == nil {
		e.t.Fatalf("recipient %s not found: %v", email, err)
	}
	e2 := &testEnv{t: e.t, srv: e.srv, st: e.st, items: e.items, shares: e.shares,
		client: e.freshClient(), userID: recip.ID, user: recip, handler: e.handler}
	e2.login(email, pass)
	return e2
}

func noteUserShareID(t *testing.T, e *testEnv, jopID string) string {
	t.Helper()
	shares, err := e.st.Read().NoteUserSharesByOwner(context.Background(), e.userID)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range shares {
		if s.NoteID == jopID {
			return s.ID
		}
	}
	t.Fatalf("no type-100 share for note %s", jopID)
	return ""
}

// TestSuspendHidesNoteShareFromRecipient: pausing a note-user share denies the
// recipient as if it did not exist, and resuming restores access — with no
// membership churn.
func TestSuspendHidesNoteShareFromRecipient(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Work", token)
	noteID := e.createNote(folderID, "Shared Note", "secret body", token)
	e2 := e.shareNoteWithUser(noteID, adminEmail, adminPass, token, false)

	// Recipient can see it initially.
	if resp, body := e2.get("/notes/" + noteID); resp.StatusCode != http.StatusOK || !strings.Contains(body, "secret body") {
		t.Fatalf("recipient pre-suspend: status %d", resp.StatusCode)
	}
	if _, body := e2.get("/notebooks?virtual=shared-with-me"); !strings.Contains(body, "Shared Note") {
		t.Fatalf("shared-with-me listing missing note pre-suspend")
	}

	shareID := noteUserShareID(t, e, noteID)
	resp := e.postForm("/shares/"+shareID+"/suspend", url.Values{"csrf": {token}, "suspend": {"1"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("suspend status %d", resp.StatusCode)
	}

	// Recipient is now denied everywhere.
	if resp, _ := e2.get("/notes/" + noteID); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("recipient post-suspend view status = %d, want 404", resp.StatusCode)
	}
	if resp, _ := e2.get("/notes/" + noteID + "/edit"); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("recipient post-suspend edit status = %d, want 404", resp.StatusCode)
	}
	if _, body := e2.get("/notebooks?virtual=shared-with-me"); strings.Contains(body, "Shared Note") {
		t.Fatalf("suspended note still in recipient's shared-with-me listing")
	}

	// Membership survives (owner can still see and resume).
	if got := noteUserShareID(t, e, noteID); got != shareID {
		t.Fatalf("share row changed/dropped on suspend")
	}
	resp = e.postForm("/shares/"+shareID+"/suspend", url.Values{"csrf": {token}, "suspend": {"0"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("resume status %d", resp.StatusCode)
	}
	if resp, body := e2.get("/notes/" + noteID); resp.StatusCode != http.StatusOK || !strings.Contains(body, "secret body") {
		t.Fatalf("recipient post-resume: status %d", resp.StatusCode)
	}
}

// TestSuspendGatesPublicLink: pausing a publish link makes the public page 404
// (indistinguishable from never-published); resuming restores it.
func TestSuspendGatesPublicLink(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Work", token)
	noteID := e.createNote(folderID, "Pub", "hello body", token)
	if resp := e.postForm("/notes/"+noteID+"/publish", url.Values{"csrf": {token}, "expiry": {"never"}}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("publish status %d", resp.StatusCode)
	}
	share, _ := e.st.Read().ShareByNote(context.Background(), e.userID, noteID)
	pub := e.publicClient()
	if resp, _ := e.publicGet(pub, "/shares/"+share.ID); resp.StatusCode != http.StatusOK {
		t.Fatalf("public pre-suspend status %d", resp.StatusCode)
	}

	if resp := e.postForm("/shares/"+share.ID+"/suspend", url.Values{"csrf": {token}, "suspend": {"1"}}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("suspend status %d", resp.StatusCode)
	}
	if resp, _ := e.publicGet(pub, "/shares/"+share.ID); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("public post-suspend status = %d, want 404", resp.StatusCode)
	}
	// The unlock and resource endpoints must also fail closed.
	if resp, _ := e.publicPost(pub, "/shares/"+share.ID+"/unlock", url.Values{"password": {"x"}}); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unlock post-suspend status = %d, want 404", resp.StatusCode)
	}

	if resp := e.postForm("/notes/"+noteID+"/publish", url.Values{"csrf": {token}, "expiry": {"never"}}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("republish status %d", resp.StatusCode)
	}
	// Re-publishing clears suspension.
	if resp, _ := e.publicGet(pub, "/shares/"+share.ID); resp.StatusCode != http.StatusOK {
		t.Fatalf("public after republish status = %d, want 200", resp.StatusCode)
	}
}

// TestSuspendCrossUserForbidden: a non-owner cannot suspend someone else's
// share, and the share stays active.
func TestSuspendCrossUserForbidden(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Work", token)
	noteID := e.createNote(folderID, "Mine", "body", token)
	if resp := e.postForm("/notes/"+noteID+"/publish", url.Values{"csrf": {token}, "expiry": {"never"}}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("publish status %d", resp.StatusCode)
	}
	share, _ := e.st.Read().ShareByNote(context.Background(), e.userID, noteID)

	// Attacker logs in as the other account and tries to suspend it.
	atk := &testEnv{t: t, srv: e.srv, st: e.st, items: e.items, shares: e.shares,
		client: e.freshClient(), handler: e.handler}
	atk.login(adminEmail, adminPass)
	resp := atk.postForm("/shares/"+share.ID+"/suspend", url.Values{"csrf": {atk.csrf()}, "suspend": {"1"}})
	// The handler redirects with a flash (shareError), never a 200 success page.
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("cross-user suspend status %d", resp.StatusCode)
	}
	got, _ := e.st.Read().ShareByID(context.Background(), share.ID)
	if got == nil || got.Suspended {
		t.Fatalf("cross-user request suspended the share: %+v", got)
	}
	// And the public link is still live.
	pub := e.publicClient()
	if resp, _ := e.publicGet(pub, "/shares/"+share.ID); resp.StatusCode != http.StatusOK {
		t.Fatalf("victim link went down after failed cross-user suspend: %d", resp.StatusCode)
	}
}

// TestPublishPasswordSealedAtRest: a web-published password is stored sealed
// (enc: prefix, not the cleartext), and the reveal path round-trips it.
func TestPublishPasswordSealedAtRest(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Work", token)
	noteID := e.createNote(folderID, "Sekret", "body", token)
	const pw = "hunter2-correct-horse"
	if resp := e.postForm("/notes/"+noteID+"/publish", url.Values{"csrf": {token}, "password": {pw}, "expiry": {"never"}}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("publish status %d", resp.StatusCode)
	}
	share, _ := e.st.Read().ShareByNote(context.Background(), e.userID, noteID)
	if share.PasswordPlain == "" || share.PasswordPlain == pw || !strings.HasPrefix(share.PasswordPlain, "enc:") {
		t.Fatalf("password not sealed at rest: %q", share.PasswordPlain)
	}
	if !strings.Contains(share.PasswordPlain, "enc:") {
		t.Fatalf("expected enc: prefix, got %q", share.PasswordPlain)
	}
	// Reveal round-trips through the published table.
	_, body := e.get("/notebooks?virtual=published&reveal=" + share.ID)
	if !strings.Contains(body, pw) {
		t.Fatalf("reveal did not surface the cleartext password")
	}
	// Without reveal, the cleartext must not appear.
	if _, body := e.get("/notebooks?virtual=published"); strings.Contains(body, pw) {
		t.Fatalf("published listing leaked password without reveal")
	}
}

// TestRevealCrossUserNoLeak: a user cannot reveal another user's publish-link
// password by guessing the share id — their owner-scoped listing has no such
// row, so nothing is revealed.
func TestRevealCrossUserNoLeak(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Work", token)
	noteID := e.createNote(folderID, "Sekret", "body", token)
	const pw = "victim-password-987"
	e.postForm("/notes/"+noteID+"/publish", url.Values{"csrf": {token}, "password": {pw}, "expiry": {"never"}})
	share, _ := e.st.Read().ShareByNote(context.Background(), e.userID, noteID)

	atk := &testEnv{t: t, srv: e.srv, st: e.st, items: e.items, shares: e.shares,
		client: e.freshClient(), handler: e.handler}
	atk.login(adminEmail, adminPass)
	_, body := atk.get("/notebooks?virtual=published&reveal=" + share.ID)
	if strings.Contains(body, pw) {
		t.Fatalf("cross-user reveal leaked the victim's password")
	}
}

// TestSuspendedShareUnpublishableFromTableAuthz: the published/shared tables'
// unshare button is the DeleteShare route, already owner-checked; a cross-user
// POST must not delete the victim's share.
func TestUnshareCrossUserForbidden(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Work", token)
	noteID := e.createNote(folderID, "Mine", "body", token)
	e.postForm("/notes/"+noteID+"/publish", url.Values{"csrf": {token}, "expiry": {"never"}})
	share, _ := e.st.Read().ShareByNote(context.Background(), e.userID, noteID)

	atk := &testEnv{t: t, srv: e.srv, st: e.st, items: e.items, shares: e.shares,
		client: e.freshClient(), handler: e.handler}
	atk.login(adminEmail, adminPass)
	atk.postForm("/shares/"+share.ID+"/unshare", url.Values{"csrf": {atk.csrf()}, "back": {"/notebooks?virtual=published"}})
	if got, _ := e.st.Read().ShareByID(context.Background(), share.ID); got == nil {
		t.Fatalf("cross-user unshare deleted the victim's publish link")
	}
}
