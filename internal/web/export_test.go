package web

import (
	"archive/tar"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"curtisanalytical.com/noplin/internal/audit"
	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/serial"
	"curtisanalytical.com/noplin/internal/settings"
	"curtisanalytical.com/noplin/internal/store"
)

// postFormRaw posts a form and returns the response with its body still open,
// so a streamed download body can be read by the caller.
func (e *testEnv) postFormRaw(path string, form url.Values) *http.Response {
	e.t.Helper()
	resp, err := e.client.PostForm(e.srv.URL+path, form)
	if err != nil {
		e.t.Fatal(err)
	}
	return resp
}

// readExportTar reads a tar archive body into a name->content map.
func readExportTar(t *testing.T, data []byte) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	tr := tar.NewReader(strings.NewReader(string(data)))
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("read tar: %v", err)
		}
		b, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("read entry %s: %v", hdr.Name, err)
		}
		out[hdr.Name] = b
	}
	return out
}

// TestExportFeatureDisabled: with the feature off, all export routes 404.
func TestExportFeatureDisabled(t *testing.T) {
	e := newTestEnv(t)
	if err := e.handler.settings.SetBool(context.Background(), settings.FeatureWebJEXExport, false); err != nil {
		t.Fatal(err)
	}
	e.handler.settings.Reload()
	e.login(userEmail, userPass)

	for _, path := range []string{"/export", "/export/manifest?scope=mine", "/export/item?name=info.json"} {
		resp, _ := e.get(path)
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s with feature off = %d, want 404", path, resp.StatusCode)
		}
	}
	resp := e.postForm("/export.jex", url.Values{"scope": {"mine"}, "csrf": {e.csrf()}})
	// csrf() renders /notebooks which is fine even with export off.
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("POST /export.jex with feature off = %d, want 404", resp.StatusCode)
	}
}

// TestExportFormRenders checks the pre-flight page renders with counts.
func TestExportFormRenders(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Research", token)
	e.createNote(folderID, "First note", "hello", token)

	resp, body := e.get("/export")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /export = %d", resp.StatusCode)
	}
	if !strings.Contains(body, "Export a JEX archive") {
		t.Fatalf("export page missing heading:\n%s", body)
	}
	if !strings.Contains(body, "Research") {
		t.Fatalf("export page missing notebook option:\n%s", body)
	}
}

// seedExport creates a folder + note owned by the user and returns the folder id.
func seedExport(t *testing.T, e *testEnv) string {
	t.Helper()
	token := e.csrf()
	folderID := e.createFolder("Work", token)
	e.createNote(folderID, "Note A", "body A", token)
	e.createNote(folderID, "Note B", "body B", token)
	return folderID
}

// TestExportMineProducesTar downloads the "mine" scope and reads back the tar.
func TestExportMineProducesTar(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	seedExport(t, e)

	resp := e.postFormRaw("/export.jex", url.Values{"scope": {"mine"}, "csrf": {e.csrf()}})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /export.jex mine = %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/octet-stream" {
		t.Fatalf("content-type = %q", ct)
	}
	if cd := resp.Header.Get("Content-Disposition"); !strings.Contains(cd, "noplin-mine-") || !strings.HasSuffix(cd, `.jex"`) {
		t.Fatalf("content-disposition = %q", cd)
	}
	body, _ := io.ReadAll(resp.Body)
	entries := readExportTar(t, body)
	// 1 folder + 2 notes = 3 entries.
	if len(entries) != 3 {
		t.Fatalf("mine export entries = %d (%v), want 3", len(entries), keysOf(entries))
	}

	// The action is audited.
	rows, _ := e.st.Read().AuditPage(context.Background(), store.AuditFilter{Action: audit.JEXExport, Limit: 10})
	if len(rows) == 0 {
		t.Fatal("expected a jex.export audit row")
	}
}

// TestExportOwnershipSplitAndEncryptedSkip verifies the mine/shared scopes
// split by ownership and that encrypted items are skipped.
func TestExportOwnershipSplitAndEncryptedSkip(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Work", token)
	plainNote := e.createNote(folderID, "Plain", "body", token)

	// An encrypted note owned by the user (saved directly through the write path).
	encID := model.NewID()
	encContent := []byte("id: " + encID + "\nparent_id: " + folderID +
		"\nencryption_cipher_text: JED01abc\nencryption_applied: 1\ntype_: 1")
	u, _ := e.st.Read().UserByID(context.Background(), e.userID)
	if _, err := e.items.Save(context.Background(), u, encID+".md", encContent, ""); err != nil {
		t.Fatal(err)
	}

	resp := e.postFormRaw("/export.jex", url.Values{"scope": {"mine"}, "csrf": {token}})
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	entries := readExportTar(t, body)
	if _, ok := entries[encID+".md"]; ok {
		t.Error("encrypted item must be skipped from the plain export")
	}
	if _, ok := entries[plainNote+".md"]; !ok {
		t.Error("plain note must be present")
	}

	// Shared scope for this user is empty (nothing shared in).
	resp = e.postFormRaw("/export.jex", url.Values{"scope": {"shared"}, "csrf": {token}})
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if n := len(readExportTar(t, body)); n != 0 {
		t.Fatalf("shared export should be empty, got %d entries", n)
	}
}

// TestExportNotebookBadFolder rejects an invalid notebook id with 400.
func TestExportNotebookBadFolder(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()

	// Not 32-hex.
	resp := e.postFormRaw("/export.jex", url.Values{"scope": {"notebook"}, "folder": {"nope"}, "csrf": {token}})
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad folder id = %d, want 400", resp.StatusCode)
	}

	// Well-formed but non-existent folder.
	resp = e.postFormRaw("/export.jex", url.Values{"scope": {"notebook"}, "folder": {model.NewID()}, "csrf": {token}})
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("unknown folder = %d, want 400", resp.StatusCode)
	}
}

// TestExportConcurrencyGuard: while one export holds the guard, a second is
// redirected with a flash.
func TestExportConcurrencyGuard(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	seedExport(t, e)

	// Simulate an in-flight export by holding the guard.
	if !e.handler.acquireExport(e.userID) {
		t.Fatal("guard should acquire cleanly")
	}
	defer e.handler.releaseExport(e.userID)

	resp := e.postFormRaw("/export.jex", url.Values{"scope": {"mine"}, "csrf": {e.csrf()}})
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("busy export = %d, want 303 redirect", resp.StatusCode)
	}
	if loc := resp.Header.Get("Location"); loc != "/export" {
		t.Fatalf("busy redirect location = %q, want /export", loc)
	}
}

// TestExportManifestAndItem exercises the browser-export data endpoints.
func TestExportManifestAndItem(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Work", token)
	noteID := e.createNote(folderID, "Note A", "body A", token)

	resp, body := e.get("/export/manifest?scope=mine")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("manifest = %d", resp.StatusCode)
	}
	if resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("manifest cache-control = %q", resp.Header.Get("Cache-Control"))
	}
	var man exportManifest
	if err := json.Unmarshal([]byte(body), &man); err != nil {
		t.Fatalf("manifest json: %v\n%s", err, body)
	}
	found := false
	for _, it := range man.Items {
		if it.JopID == noteID {
			found = true
		}
	}
	if !found {
		t.Fatalf("manifest missing the note: %+v", man.Items)
	}

	// /export/item allowlist: a valid <32hex>.md name returns the stored bytes.
	resp, body = e.get("/export/item?name=" + noteID + ".md")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("export/item = %d", resp.StatusCode)
	}
	if _, err := serial.ParseDoc([]byte(body)); err != nil {
		t.Fatalf("export/item did not return a serialized item: %v", err)
	}

	// Disallowed names are rejected before any store lookup.
	for _, bad := range []string{"../secret", "notes/x", "foo.txt", ""} {
		resp, _ := e.get("/export/item?name=" + url.QueryEscape(bad))
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("export/item name %q = %d, want 400", bad, resp.StatusCode)
		}
	}
	// A well-formed but absent name is 404.
	resp, _ = e.get("/export/item?name=" + model.NewID() + ".md")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("absent item = %d, want 404", resp.StatusCode)
	}
}

// TestExportItemScoping: user B cannot fetch user A's item names.
func TestExportItemScoping(t *testing.T) {
	e := newTestEnv(t)
	// User A creates a note.
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Work", token)
	noteID := e.createNote(folderID, "Secret", "top secret", token)

	// User B (admin account from the harness) logs in and tries to fetch it.
	e.login(adminEmail, adminPass)
	resp, _ := e.get("/export/item?name=" + noteID + ".md")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("cross-user item fetch = %d, want 404", resp.StatusCode)
	}
}

func keysOf(m map[string][]byte) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
