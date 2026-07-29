package web

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"curtisanalytical.com/noplin/internal/store"
)

// publishFixture logs in, creates a note and returns (noteID, csrf).
func publishFixture(t *testing.T, e *testEnv) (string, string) {
	t.Helper()
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Book", token)
	noteID := e.createNote(folderID, "Secret note", "body text", token)
	return noteID, token
}

// TestPublishPasswordRevealOwnerFlow: the stored password is hidden by
// default, revealed only on the explicit ?reveal=1 link, and hideable again.
func TestPublishPasswordRevealOwnerFlow(t *testing.T) {
	e := newTestEnv(t)
	noteID, token := publishFixture(t, e)

	resp := e.postForm("/notes/"+noteID+"/publish", url.Values{
		"csrf": {token}, "password": {"hunter-pub-1"}, "expiry": {"never"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("publish = %d", resp.StatusCode)
	}

	_, body := e.get("/notes/" + noteID + "?sharing=1")
	if !strings.Contains(body, "Reveal password") {
		t.Fatalf("panel should offer a reveal link:\n%s", body)
	}
	if strings.Contains(body, "hunter-pub-1") {
		t.Fatal("password must not render without ?reveal=1")
	}

	_, body = e.get("/notes/" + noteID + "?sharing=1&reveal=1")
	if !strings.Contains(body, "<code>hunter-pub-1</code>") {
		t.Fatalf("reveal should show the password:\n%s", body)
	}
	if !strings.Contains(body, "Hide") {
		t.Fatal("reveal state should offer a Hide link")
	}

	// The warning about recoverable storage is on the publish form of an
	// unpublished note.
	resp = e.postForm("/notes/"+noteID+"/unpublish", url.Values{"csrf": {token}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("unpublish = %d", resp.StatusCode)
	}
	_, body = e.get("/notes/" + noteID + "?sharing=1")
	if !strings.Contains(body, "do not reuse a password") {
		t.Fatal("publish form should warn about recoverable storage")
	}
}

// TestPublishPasswordLegacyHashOnly: a share protected before recoverable
// storage existed (hash set, plain empty) shows the legacy hint, not a broken
// reveal link.
func TestPublishPasswordLegacyHashOnly(t *testing.T) {
	e := newTestEnv(t)
	noteID, token := publishFixture(t, e)

	resp := e.postForm("/notes/"+noteID+"/publish", url.Values{
		"csrf": {token}, "password": {"legacy-pass-1"}, "expiry": {"never"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("publish = %d", resp.StatusCode)
	}
	// Simulate the pre-feature row: wipe password_plain, keep the hash.
	if err := e.st.WriteTx(context.Background(), func(q store.Q) error {
		s, err := q.ShareByNote(context.Background(), e.userID, noteID)
		if err != nil || s == nil {
			t.Fatalf("share lookup: %v %v", s, err)
		}
		s.PasswordPlain = ""
		return q.UpdateShare(context.Background(), s)
	}); err != nil {
		t.Fatal(err)
	}

	_, body := e.get("/notes/" + noteID + "?sharing=1")
	if !strings.Contains(body, "set before password viewing existed") {
		t.Fatalf("legacy share should show the hint:\n%s", body)
	}
	if strings.Contains(body, "Reveal password") {
		t.Fatal("legacy share must not offer a reveal link")
	}
	// reveal=1 on a legacy share reveals nothing.
	_, body = e.get("/notes/" + noteID + "?sharing=1&reveal=1")
	if strings.Contains(body, "legacy-pass-1") {
		t.Fatal("legacy share has nothing to reveal")
	}
}

// TestRepublishWithoutPasswordClearsBoth: republishing with a blank password
// removes protection and the stored plaintext together.
func TestRepublishWithoutPasswordClearsBoth(t *testing.T) {
	e := newTestEnv(t)
	noteID, token := publishFixture(t, e)

	e.postForm("/notes/"+noteID+"/publish", url.Values{
		"csrf": {token}, "password": {"first-pass-1"}, "expiry": {"never"}})
	e.postForm("/notes/"+noteID+"/publish", url.Values{
		"csrf": {token}, "password": {""}, "expiry": {"never"}})

	s, err := e.st.Read().ShareByNote(context.Background(), e.userID, noteID)
	if err != nil || s == nil {
		t.Fatalf("share lookup: %v %v", s, err)
	}
	if s.PasswordHash != "" || s.PasswordPlain != "" {
		t.Fatalf("blank republish should clear hash AND plain, got %+v", s)
	}
	_, body := e.get("/notes/" + noteID + "?sharing=1")
	if !strings.Contains(body, "Password protection: off") {
		t.Fatal("panel should show protection off")
	}
}
