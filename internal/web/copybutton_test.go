package web

import (
	"context"
	"net/url"
	"strings"
	"testing"
)

// TestCopyButtonsRendered confirms a copy-to-clipboard button sits next to
// every public link and revealed password, on both the note page and the
// published-notes table.
func TestCopyButtonsRendered(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Work", token)
	noteID := e.createNote(folderID, "Pub", "body", token)
	const pw = "copy-me-please"
	if resp := e.postForm("/notes/"+noteID+"/publish", url.Values{"csrf": {token}, "password": {pw}, "expiry": {"never"}}); resp.StatusCode >= 400 {
		t.Fatalf("publish status %d", resp.StatusCode)
	}
	share, _ := e.st.Read().ShareByNote(context.Background(), e.userID, noteID)

	_ = share
	// Note page: copy button next to the public link, carrying the URL.
	_, body := e.get("/notes/" + noteID + "?sharing=1")
	if strings.Count(body, `class="copybtn"`) < 1 {
		t.Fatalf("note page: no copy button next to public link")
	}
	if !strings.Contains(body, `data-copy="`) || !strings.Contains(body, "/shares/"+share.ID) {
		t.Fatalf("note page: copy button missing the link value")
	}

	// Note page with reveal: a copy button next to the revealed password too.
	_, body = e.get("/notes/" + noteID + "?sharing=1&reveal=1")
	if !strings.Contains(body, pw) || strings.Count(body, `class="copybtn"`) < 2 {
		t.Fatalf("note page reveal: expected copy buttons for link and password")
	}

	// Published table: copy button in the public-link cell.
	_, body = e.get("/notebooks?virtual=published")
	if !strings.Contains(body, `class="copybtn"`) {
		t.Fatalf("published table: no copy button next to public link")
	}

	// Published table with reveal: copy button next to the revealed password.
	_, body = e.get("/notebooks?virtual=published&reveal=" + share.ID)
	if !strings.Contains(body, pw) || strings.Count(body, `class="copybtn"`) < 2 {
		t.Fatalf("published table reveal: expected copy buttons for link and password")
	}
}
