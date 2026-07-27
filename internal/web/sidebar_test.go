package web

import (
	"strings"
	"testing"
)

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
	want := `href="/notebooks?folder=` + folderID + `" class="active"`
	if !strings.Contains(body, want) {
		t.Fatalf("note view sidebar did not mark %q active:\n%s", folderID, body)
	}
}
