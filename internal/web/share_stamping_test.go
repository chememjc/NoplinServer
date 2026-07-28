package web

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"curtisanalytical.com/noplin/internal/service"
)

// runShareSyncToFixedPoint drives the share reconciler (which the web test env
// does not run in the background) until its own emitted changes stop producing
// new work, mirroring internal/service/sharesync_test.go's runToFixedPoint.
func (e *testEnv) runShareSyncToFixedPoint() {
	e.t.Helper()
	ctx := context.Background()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	rs := service.NewShareSync(e.st, log, 0)
	prev := -1
	for i := 0; i < 20; i++ {
		if err := rs.RunOnce(ctx); err != nil {
			e.t.Fatal(err)
		}
		chs, err := e.st.Read().ChangesAfterGlobal(ctx, 0, 1_000_000)
		if err != nil {
			e.t.Fatal(err)
		}
		if len(chs) == prev {
			return
		}
		prev = len(chs)
	}
	e.t.Fatalf("share reconciler did not converge after 20 passes")
}

// TestWebNoteCreateInSharedFolderVisibleToRecipient: with server-side share
// stamping, a note the OWNER creates through the web form AFTER the share is
// accepted inherits the folder's share stamp and, once the reconciler fans the
// grant out, becomes visible to the recipient — no desktop client involved.
// A read-only recipient, by contrast, may not create notes in that folder.
func TestWebNoteCreateInSharedFolderVisibleToRecipient(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("TeamStamp", token)

	// Share via the web flow; recipient (read-only) accepts.
	e2 := e.shareFolderWithAccepted(folderID, adminEmail, adminPass, token, false)

	// Owner creates a NEW note in the shared folder via POST /notes.
	noteID := e.createNote(folderID, "Born shared", "written after sharing", token)

	// The new item's grant fan-out is the reconciler's job.
	e.runShareSyncToFixedPoint()

	// The recipient can open the note.
	resp, body := e2.get("/notes/" + noteID)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("recipient GET /notes/%s = %d, want 200:\n%s", noteID, resp.StatusCode, body)
	}
	if !strings.Contains(body, "Born shared") || !strings.Contains(body, "written after sharing") {
		t.Fatalf("recipient note page missing shared note content:\n%s", body)
	}

	// And the note appears in the folder's notes listing as the recipient.
	hresp, jbody := e2.get("/notebooks/" + folderID + "/notes")
	if hresp.StatusCode != http.StatusOK {
		t.Fatalf("recipient GET /notebooks/%s/notes = %d, want 200:\n%s", folderID, hresp.StatusCode, jbody)
	}
	var nr notesJSON
	if err := json.Unmarshal([]byte(jbody), &nr); err != nil {
		t.Fatalf("bad JSON: %v\n%s", err, jbody)
	}
	found := false
	for _, n := range nr.Notes {
		if n.ID == noteID && n.Title == "Born shared" {
			found = true
		}
	}
	if !found {
		t.Fatalf("recipient notes listing missing note %s: %+v", noteID, nr.Notes)
	}

	// A READ-ONLY recipient POSTing a new note into the shared folder is 403.
	rresp := e2.postForm("/notes", url.Values{
		"folder": {folderID}, "title": {"intruder"}, "body": {"nope"}, "csrf": {e2.csrf()},
	})
	if rresp.StatusCode != http.StatusForbidden {
		t.Fatalf("read-only recipient note create = %d, want 403", rresp.StatusCode)
	}
}
