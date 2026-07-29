package web

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"curtisanalytical.com/noplin/internal/settings"
)

func TestClampNoteWidth(t *testing.T) {
	cases := []struct{ in, want int64 }{
		{0, 0},
		{100, 600},
		{600, 600},
		{2000, 2000},
		{3840, 3840},
		{99999, 3840},
	}
	for _, c := range cases {
		if got := clampNoteWidth(c.in); got != c.want {
			t.Errorf("clampNoteWidth(%d) = %d, want %d", c.in, got, c.want)
		}
	}
}

// userWidth reloads the fixture user and returns the stored override.
func (e *testEnv) userWidth() int64 {
	e.t.Helper()
	u, err := e.st.Read().UserByID(context.Background(), e.userID)
	if err != nil || u == nil {
		e.t.Fatalf("reload user: %v", err)
	}
	return u.MaxNoteWidth
}

// TestAccountNoteWidthOverride covers the user-facing flow: set an override,
// see it on rendered pages, reject garbage, clear it via the unchecked box.
func TestAccountNoteWidthOverride(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()

	// Default: pages carry the system default width.
	_, body := e.get("/notebooks")
	if !strings.Contains(body, "--textcap:1200px") {
		t.Fatalf("default page missing --textcap:1200px:\n%s", body)
	}
	// The account page offers the override section by default.
	_, body = e.get("/account")
	if !strings.Contains(body, `action="/account/note_width"`) {
		t.Fatalf("account page missing note width section:\n%s", body)
	}

	// Set an override.
	resp := e.postForm("/account/note_width", url.Values{
		"csrf": {token}, "override": {"1"}, "width": {"1440"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("set override status %d", resp.StatusCode)
	}
	if got := e.userWidth(); got != 1440 {
		t.Fatalf("stored width = %d, want 1440", got)
	}
	_, body = e.get("/notebooks")
	if !strings.Contains(body, "--textcap:1440px") {
		t.Fatalf("page missing --textcap:1440px after override:\n%s", body)
	}

	// Non-numeric width: flash error, stored value unchanged.
	resp = e.postForm("/account/note_width", url.Values{
		"csrf": {token}, "override": {"1"}, "width": {"abc"},
	})
	if resp.StatusCode != http.StatusSeeOther || !hasFlash(e, resp, "Note width") {
		t.Fatalf("bad width: status %d, want redirect with flash", resp.StatusCode)
	}
	if got := e.userWidth(); got != 1440 {
		t.Fatalf("stored width after bad input = %d, want 1440", got)
	}

	// Out-of-range values clamp instead of failing.
	resp = e.postForm("/account/note_width", url.Values{
		"csrf": {token}, "override": {"1"}, "width": {"99999"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("clamp width status %d", resp.StatusCode)
	}
	if got := e.userWidth(); got != 3840 {
		t.Fatalf("stored width = %d, want clamp to 3840", got)
	}

	// Unchecked box clears the override (back to system default).
	resp = e.postForm("/account/note_width", url.Values{
		"csrf": {token}, "width": {"1440"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("clear override status %d", resp.StatusCode)
	}
	if got := e.userWidth(); got != 0 {
		t.Fatalf("stored width after clear = %d, want 0", got)
	}
	_, body = e.get("/notebooks")
	if !strings.Contains(body, "--textcap:1200px") {
		t.Fatalf("page missing --textcap:1200px after clear:\n%s", body)
	}
}

func TestAccountNoteWidthCSRF(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	resp := e.postForm("/account/note_width", url.Values{
		"override": {"1"}, "width": {"1440"},
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("POST without csrf must be 403, got %d", resp.StatusCode)
	}
}

// TestNoteWidthOverrideDisallowed: with notes.max_width_allow_override=false
// the account section disappears, the POST route 404s, and a stored user
// override is ignored at render time.
func TestNoteWidthOverrideDisallowed(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	e.login(userEmail, userPass)
	token := e.csrf()

	// Store an override while it is still allowed.
	resp := e.postForm("/account/note_width", url.Values{
		"csrf": {token}, "override": {"1"}, "width": {"1440"},
	})
	if resp.StatusCode != http.StatusSeeOther || e.userWidth() != 1440 {
		t.Fatalf("precondition: override not stored (status %d)", resp.StatusCode)
	}

	if err := e.handler.settings.SetBool(ctx, settings.NotesMaxWidthOverride, false); err != nil {
		t.Fatal(err)
	}

	// Section hidden entirely.
	_, body := e.get("/account")
	if strings.Contains(body, "/account/note_width") || strings.Contains(body, "Override system default") {
		t.Fatalf("account page still shows note width section when disallowed:\n%s", body)
	}
	// Route goes dark.
	resp = e.postForm("/account/note_width", url.Values{
		"csrf": {token}, "override": {"1"}, "width": {"1500"},
	})
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("disallowed POST status = %d, want 404", resp.StatusCode)
	}
	if got := e.userWidth(); got != 1440 {
		t.Fatalf("stored width changed on disallowed POST: %d", got)
	}
	// Stored value ignored: pages fall back to the system default.
	_, body = e.get("/notebooks")
	if !strings.Contains(body, "--textcap:1200px") || strings.Contains(body, "--textcap:1440px") {
		t.Fatalf("disallowed override still applied:\n%s", body)
	}
}

// TestAdminNoteWidthDefault: the admin sets the system default; renders
// follow; bad input flashes; out-of-range clamps; reset restores 1200.
func TestAdminNoteWidthDefault(t *testing.T) {
	e := newTestEnv(t)
	e.login(adminEmail, adminPass)
	token := e.csrf()

	resp := e.postForm("/admin/settings/notes.max_width_default", url.Values{
		"csrf": {token}, "value": {"1500"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("set default status %d", resp.StatusCode)
	}
	_, body := e.get("/notebooks")
	if !strings.Contains(body, "--textcap:1500px") {
		t.Fatalf("page missing --textcap:1500px after admin change:\n%s", body)
	}
	// The settings page shows the new value as a DB-sourced setting.
	_, body = e.get("/admin/settings")
	if !strings.Contains(body, "1500 px (db)") {
		t.Fatalf("admin settings page missing width value:\n%s", body)
	}

	// Bad value: flash, unchanged.
	resp = e.postForm("/admin/settings/notes.max_width_default", url.Values{
		"csrf": {token}, "value": {"abc"},
	})
	if resp.StatusCode != http.StatusSeeOther || !hasFlash(e, resp, "Note width") {
		t.Fatalf("bad value: status %d, want redirect with flash", resp.StatusCode)
	}
	_, body = e.get("/notebooks")
	if !strings.Contains(body, "--textcap:1500px") {
		t.Fatalf("bad value changed the width:\n%s", body)
	}

	// Out-of-range clamps.
	resp = e.postForm("/admin/settings/notes.max_width_default", url.Values{
		"csrf": {token}, "value": {"99999"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("clamp value status %d", resp.StatusCode)
	}
	_, body = e.get("/notebooks")
	if !strings.Contains(body, "--textcap:3840px") {
		t.Fatalf("page missing clamped --textcap:3840px:\n%s", body)
	}

	// Reset returns to the built-in default.
	resp = e.postForm("/admin/settings/notes.max_width_default", url.Values{
		"csrf": {token}, "action": {"reset"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("reset status %d", resp.StatusCode)
	}
	_, body = e.get("/notebooks")
	if !strings.Contains(body, "--textcap:1200px") {
		t.Fatalf("page missing --textcap:1200px after reset:\n%s", body)
	}
}

// TestPublicShareNoteWidth: the public page uses the admin default only — a
// publishing owner's personal override must not leak to anonymous viewers.
func TestPublicShareNoteWidth(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Work", token)
	noteID := e.createNote(folderID, "Wide Note", "hello body", token)

	// Owner sets a personal override; it must not affect the public page.
	resp := e.postForm("/account/note_width", url.Values{
		"csrf": {token}, "override": {"1"}, "width": {"1440"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("set override status %d", resp.StatusCode)
	}

	resp = e.postForm("/notes/"+noteID+"/publish", url.Values{"csrf": {token}, "expiry": {"never"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("publish status %d", resp.StatusCode)
	}
	share, err := e.st.Read().ShareByNote(ctx, e.userID, noteID)
	if err != nil || share == nil {
		t.Fatalf("share not created: %v", err)
	}

	pub := e.publicClient()
	_, pbody := e.publicGet(pub, "/shares/"+share.ID)
	if !strings.Contains(pbody, "max-width: 1200px") {
		t.Fatalf("public page missing default max-width: 1200px:\n%s", pbody)
	}
	if strings.Contains(pbody, "1440px") {
		t.Fatalf("public page leaked the owner's override:\n%s", pbody)
	}

	// The admin default is followed.
	if err := e.handler.settings.SetInt(ctx, settings.NotesMaxWidthDefault, 1500); err != nil {
		t.Fatal(err)
	}
	_, pbody = e.publicGet(pub, "/shares/"+share.ID)
	if !strings.Contains(pbody, "max-width: 1500px") {
		t.Fatalf("public page ignored the admin default:\n%s", pbody)
	}
}
