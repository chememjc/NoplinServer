package web

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// createSubFolder posts a new notebook under parent and returns its jop id.
func (e *testEnv) createSubFolder(title, parent, csrf string) string {
	e.t.Helper()
	resp := e.postForm("/notebooks", url.Values{
		"title": {title}, "parent": {parent}, "csrf": {csrf},
	})
	if resp.StatusCode != http.StatusSeeOther {
		e.t.Fatalf("create sub folder: status %d", resp.StatusCode)
	}
	return strings.TrimPrefix(resp.Header.Get("Location"), "/notebooks?folder=")
}

// TestSidebarOnNoteCentricPages: /notebooks, note view and note edit all
// render the persistent notebooks sidebar with the folder tree, so switching
// notebooks doesn't require a trip back through /notebooks.
func TestSidebarOnNoteCentricPages(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Work", token)
	noteID := e.createNote(folderID, "Sidebar note", "body", token)

	for _, path := range []string{
		"/notebooks",
		"/notebooks?folder=" + folderID,
		"/notes/" + noteID,
		"/notes/" + noteID + "/edit",
	} {
		_, body := e.get(path)
		if !strings.Contains(body, `<aside class="sidebar">`) {
			t.Fatalf("%s missing sidebar aside:\n%s", path, body)
		}
		if !strings.Contains(body, "Work") {
			t.Fatalf("%s sidebar missing folder tree entry:\n%s", path, body)
		}
	}
}

// TestSidebarAbsentOnNonNoteCentricPages: /account and /admin/settings are
// not note-centric, so they must not gain the sidebar (or its layout class).
func TestSidebarAbsentOnNonNoteCentricPages(t *testing.T) {
	e := newTestEnv(t)
	e.login(adminEmail, adminPass)

	for _, path := range []string{"/account", "/admin/settings"} {
		_, body := e.get(path)
		if strings.Contains(body, `class="sidebar"`) {
			t.Fatalf("%s unexpectedly has a sidebar:\n%s", path, body)
		}
		if strings.Contains(body, `class="withside"`) {
			t.Fatalf("%s unexpectedly has the withside layout class:\n%s", path, body)
		}
	}
}

// TestSidebarSelectsCurrentFolder: the sidebar tree marks the note's own
// notebook active, mirroring the old notebooks-page-only behavior.
func TestSidebarSelectsCurrentFolder(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Selected", token)
	noteID := e.createNote(folderID, "Note", "body", token)

	_, body := e.get("/notes/" + noteID)
	if !strings.Contains(body, `data-folder-id="`+folderID+`" open`) {
		t.Fatalf("note view sidebar did not pre-expand %q:\n%s", folderID, body)
	}
	if !strings.Contains(body, `<span class="treelink active">Selected</span>`) {
		t.Fatalf("note view sidebar did not mark the folder active:\n%s", body)
	}
}

// TestSidebarTreeCollapsedByDefault: with nothing selected, no notebook
// <details> is pre-expanded — the tree starts fully collapsed.
func TestSidebarTreeCollapsedByDefault(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	parentID := e.createFolder("A", token)
	childID := e.createSubFolder("B", parentID, token)

	_, body := e.get("/notebooks")
	for _, id := range []string{parentID, childID} {
		if !strings.Contains(body, `data-folder-id="`+id+`"`) {
			t.Fatalf("folder %s missing from sidebar tree:\n%s", id, body)
		}
		if strings.Contains(body, `data-folder-id="`+id+`" open`) {
			t.Fatalf("folder %s should not be pre-expanded without a selection:\n%s", id, body)
		}
	}
}

// TestSidebarAutoExpandsChainToNote: viewing a note pre-expands every folder
// from its notebook up to the root, marks the note link active, and
// pre-renders only the selected notebook's note list (siblings stay lazy).
func TestSidebarAutoExpandsChainToNote(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	aID := e.createFolder("A", token)
	bID := e.createSubFolder("B", aID, token)
	siblingID := e.createFolder("Sibling", token)
	noteID := e.createNote(bID, "Deep note", "body", token)

	_, body := e.get("/notes/" + noteID)
	for _, id := range []string{aID, bID} {
		if !strings.Contains(body, `data-folder-id="`+id+`" open`) {
			t.Fatalf("folder %s in the selected chain should be pre-expanded:\n%s", id, body)
		}
	}
	if strings.Contains(body, `data-folder-id="`+siblingID+`" open`) {
		t.Fatalf("unrelated folder %s should stay collapsed:\n%s", siblingID, body)
	}
	if !strings.Contains(body, `href="/notes/`+noteID+`" class="notelink active"`) {
		t.Fatalf("current note link should carry notelink active:\n%s", body)
	}
	// The selected notebook's notes are server-rendered (no lazy marker) ...
	if !strings.Contains(body, `data-notes-for="`+bID+`">`) {
		t.Fatalf("selected folder %s note list should be pre-loaded:\n%s", bID, body)
	}
	if strings.Contains(body, `data-notes-for="`+bID+`" data-unloaded="1"`) {
		t.Fatalf("selected folder %s note list should not be marked unloaded:\n%s", bID, body)
	}
	// ... while an unrelated folder's list stays lazy.
	if !strings.Contains(body, `data-notes-for="`+siblingID+`" data-unloaded="1"`) {
		t.Fatalf("unrelated folder %s note list should be marked unloaded:\n%s", siblingID, body)
	}
}

// TestSidebarPreloadsSelectedFolderNotes: /notebooks?folder=X pre-renders X's
// notes in the sidebar (no lazy-load marker), with titles HTML-escaped.
func TestSidebarPreloadsSelectedFolderNotes(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Work", token)
	noteID := e.createNote(folderID, `Sneaky <b>title</b>`, "body", token)

	_, body := e.get("/notebooks?folder=" + folderID)
	if !strings.Contains(body, `data-notes-for="`+folderID+`">`) {
		t.Fatalf("selected folder note list should be pre-loaded:\n%s", body)
	}
	if strings.Contains(body, `data-notes-for="`+folderID+`" data-unloaded="1"`) {
		t.Fatalf("selected folder note list should not be marked unloaded:\n%s", body)
	}
	if !strings.Contains(body, `href="/notes/`+noteID+`" class="notelink"`) {
		t.Fatalf("sidebar missing pre-rendered note link:\n%s", body)
	}
	// The note title's HTML metacharacters must be escaped in the output.
	if strings.Contains(body, "Sneaky <b>title</b>") {
		t.Fatalf("note title rendered unescaped:\n%s", body)
	}
	if !strings.Contains(body, "Sneaky &lt;b&gt;title&lt;/b&gt;") {
		t.Fatalf("escaped note title missing from sidebar:\n%s", body)
	}
}
