package web

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// notesJSON mirrors the GET /notebooks/{jopID}/notes response body.
type notesJSON struct {
	Notes []struct {
		ID        string `json:"id"`
		Title     string `json:"title"`
		Published bool   `json:"published"`
	} `json:"notes"`
}

// TestNotebookNotesEndpointOwner: the owner gets 200 JSON with id, title and
// published for each note; titles are JSON-escaped so no raw HTML reaches
// the wire.
func TestNotebookNotesEndpointOwner(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Work", token)
	plainID := e.createNote(folderID, "Plain <b>note</b>", "body", token)
	pubID := e.createNote(folderID, "Announced", "body", token)
	resp := e.postForm("/notes/"+pubID+"/publish", url.Values{"csrf": {token}, "expiry": {"never"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("publish status %d", resp.StatusCode)
	}

	hresp, body := e.get("/notebooks/" + folderID + "/notes")
	if hresp.StatusCode != http.StatusOK {
		t.Fatalf("owner status %d, want 200:\n%s", hresp.StatusCode, body)
	}
	if ct := hresp.Header.Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Fatalf("Content-Type = %q, want application/json", ct)
	}
	if cc := hresp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", cc)
	}
	// The title's HTML metacharacters must not appear raw in the body
	// (encoding/json escapes < > & by default).
	if strings.Contains(body, "<b>") {
		t.Fatalf("raw HTML metacharacters leaked into JSON body:\n%s", body)
	}
	var nr notesJSON
	if err := json.Unmarshal([]byte(body), &nr); err != nil {
		t.Fatalf("bad JSON: %v\n%s", err, body)
	}
	if len(nr.Notes) != 2 {
		t.Fatalf("got %d notes, want 2:\n%s", len(nr.Notes), body)
	}
	byID := map[string]struct {
		Title     string
		Published bool
	}{}
	for _, n := range nr.Notes {
		byID[n.ID] = struct {
			Title     string
			Published bool
		}{n.Title, n.Published}
	}
	if got := byID[plainID]; got.Title != "Plain <b>note</b>" || got.Published {
		t.Fatalf("plain note = %+v, want unpublished with decoded title", got)
	}
	if got := byID[pubID]; got.Title != "Announced" || !got.Published {
		t.Fatalf("published note = %+v, want published:true", got)
	}
}

// TestNotebookNotesEndpointEmptyFolder: an empty notebook answers with an
// empty array, never null.
func TestNotebookNotesEndpointEmptyFolder(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Empty", token)

	hresp, body := e.get("/notebooks/" + folderID + "/notes")
	if hresp.StatusCode != http.StatusOK {
		t.Fatalf("status %d, want 200:\n%s", hresp.StatusCode, body)
	}
	if !strings.Contains(body, `"notes":[]`) {
		t.Fatalf(`empty folder should serialize "notes":[] (never null):%s`, body)
	}
}

// TestNotebookNotesEndpointForeignFolder404: another user's folder must be
// indistinguishable from a nonexistent one, and no titles may leak.
func TestNotebookNotesEndpointForeignFolder404(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Private", token)
	e.createNote(folderID, "TopSecretTitle", "body", token)

	e2 := &testEnv{t: t, srv: e.srv, st: e.st, items: e.items, shares: e.shares,
		client: e.freshClient(), handler: e.handler}
	e2.login(adminEmail, adminPass)
	hresp, body := e2.get("/notebooks/" + folderID + "/notes")
	if hresp.StatusCode != http.StatusNotFound {
		t.Fatalf("foreign folder status %d, want 404:\n%s", hresp.StatusCode, body)
	}
	if strings.Contains(body, "TopSecretTitle") || strings.Contains(body, "Private") {
		t.Fatalf("foreign 404 leaked titles:\n%s", body)
	}
}

// TestNotebookNotesEndpointUnauthenticated: no session redirects to /login
// like every other authed page.
func TestNotebookNotesEndpointUnauthenticated(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Work", token)

	hresp, _ := e.publicGet(e.publicClient(), "/notebooks/"+folderID+"/notes")
	if hresp.StatusCode != http.StatusSeeOther || hresp.Header.Get("Location") != "/login" {
		t.Fatalf("unauthenticated: status %d loc %q, want 303 /login",
			hresp.StatusCode, hresp.Header.Get("Location"))
	}
}

// TestNotebookNotesEndpointNonFolder404: a note's jopID and a garbage id both
// answer 404 — only folders have note lists.
func TestNotebookNotesEndpointNonFolder404(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Work", token)
	noteID := e.createNote(folderID, "A note", "body", token)

	for _, id := range []string{noteID, "deadbeefdeadbeefdeadbeefdeadbeef"} {
		hresp, body := e.get("/notebooks/" + id + "/notes")
		if hresp.StatusCode != http.StatusNotFound {
			t.Fatalf("id %s: status %d, want 404:\n%s", id, hresp.StatusCode, body)
		}
	}
}

// TestNotebookNotesEndpointShareRecipient: an accepted folder-share recipient
// can list the shared folder's notes.
func TestNotebookNotesEndpointShareRecipient(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Team", token)
	noteID := e.createNote(folderID, "Shared note", "body", token)
	e2 := e.shareFolderWithAccepted(folderID, adminEmail, adminPass, token, false)

	hresp, body := e2.get("/notebooks/" + folderID + "/notes")
	if hresp.StatusCode != http.StatusOK {
		t.Fatalf("share recipient status %d, want 200:\n%s", hresp.StatusCode, body)
	}
	var nr notesJSON
	if err := json.Unmarshal([]byte(body), &nr); err != nil {
		t.Fatalf("bad JSON: %v\n%s", err, body)
	}
	if len(nr.Notes) != 1 || nr.Notes[0].ID != noteID || nr.Notes[0].Title != "Shared note" {
		t.Fatalf("share recipient notes = %+v, want the shared note %s", nr.Notes, noteID)
	}
}
