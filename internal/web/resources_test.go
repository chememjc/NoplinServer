package web

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"curtisanalytical.com/noplin/internal/model"
)

// seedResource stores the two items rows that make up a Joplin resource for
// user u: the metadata item "<id>.md" (jop_type 4, carrying the mime prop)
// and the raw blob item ".resource/<id>". Both go through the normal write
// path so user_items access rows are created exactly as sync would.
func seedResource(t *testing.T, e *testEnv, u *model.User, resID, title, mime string, blob []byte) {
	t.Helper()
	ctx := context.Background()
	meta := []byte(title + "\n\n" +
		"id: " + resID + "\n" +
		"mime: " + mime + "\n" +
		"updated_time: 2023-11-14T23:13:20.000Z\n" +
		"type_: 4")
	if _, err := e.items.Save(ctx, u, resID+".md", meta, ""); err != nil {
		t.Fatalf("seed resource meta: %v", err)
	}
	if _, err := e.items.Save(ctx, u, ".resource/"+resID, blob, ""); err != nil {
		t.Fatalf("seed resource blob: %v", err)
	}
}

// TestResourceOwnerInlineImage: the owner fetches their own image resource and
// gets it inline with the declared image Content-Type, nosniff and no-store.
func TestResourceOwnerInlineImage(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)

	resID := model.NewID()
	blob := []byte("\x89PNG-fake-image-bytes")
	seedResource(t, e, e.user, resID, "photo.png", "image/png", blob)

	resp, body := e.get("/resources/" + resID)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Type"); got != "image/png" {
		t.Errorf("Content-Type = %q, want image/png", got)
	}
	if got := resp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
	}
	if got := resp.Header.Get("Cache-Control"); got != "private, no-store" {
		t.Errorf("Cache-Control = %q, want private, no-store", got)
	}
	if got := resp.Header.Get("Content-Disposition"); got != "inline" {
		t.Errorf("Content-Disposition = %q, want inline", got)
	}
	if body != string(blob) {
		t.Errorf("body = %q, want the stored blob %q", body, blob)
	}
}

// TestResourceNonImageIsAttachment: anything not on the inline-image
// allowlist (uploader-controlled mime) is forced to an octet-stream
// attachment with a sanitized filename.
func TestResourceNonImageIsAttachment(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)

	resID := model.NewID()
	blob := []byte("%PDF-1.7 fake")
	// Title carries characters that must never reach the quoted header value.
	seedResource(t, e, e.user, resID, `My "Report"; <evil>.pdf`, "application/pdf", blob)

	resp, body := e.get("/resources/" + resID)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Type"); got != "application/octet-stream" {
		t.Errorf("Content-Type = %q, want application/octet-stream", got)
	}
	cd := resp.Header.Get("Content-Disposition")
	if !strings.HasPrefix(cd, `attachment; filename="`) {
		t.Errorf("Content-Disposition = %q, want attachment with filename", cd)
	}
	if strings.Contains(cd, `\`) || strings.Count(cd, `"`) != 2 {
		t.Errorf("Content-Disposition not sanitized: %q", cd)
	}
	if !strings.Contains(cd, "MyReportevil.pdf") {
		t.Errorf("Content-Disposition = %q, want sanitized title-derived filename", cd)
	}
	if got := resp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
	}
	if body != string(blob) {
		t.Errorf("body = %q, want the stored blob %q", body, blob)
	}

	// An SVG declares an image/* mime but is an active document; it must take
	// the attachment path, never inline with its declared type.
	svgID := model.NewID()
	seedResource(t, e, e.user, svgID, "pic.svg", "image/svg+xml", []byte("<svg/>"))
	resp, _ = e.get("/resources/" + svgID)
	if got := resp.Header.Get("Content-Type"); got != "application/octet-stream" {
		t.Errorf("svg Content-Type = %q, want application/octet-stream", got)
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Disposition"), "attachment;") {
		t.Errorf("svg Content-Disposition = %q, want attachment", resp.Header.Get("Content-Disposition"))
	}
}

// TestResourceCrossUserIs404: user B requesting user A's resource gets the
// same 404 as a nonexistent id — no existence oracle.
func TestResourceCrossUserIs404(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)

	resID := model.NewID()
	seedResource(t, e, e.user, resID, "secret.png", "image/png", []byte("SECRET-IMG"))

	// A different account (the admin user) with its own session.
	c := e.freshClient()
	if resp := e.postFormAs(c, "/login", url.Values{
		"email": {adminEmail}, "password": {adminPass},
	}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("admin login status %d", resp.StatusCode)
	}
	resp, err := c.Get(e.srv.URL + "/resources/" + resID)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := readAll(resp)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("cross-user fetch status %d, want 404", resp.StatusCode)
	}
	if strings.Contains(body, "SECRET-IMG") {
		t.Fatalf("cross-user fetch leaked the blob:\n%s", body)
	}
}

// TestResourceUnauthenticatedRedirects: no session means the authed wrapper
// bounces to /login before any store read.
func TestResourceUnauthenticatedRedirects(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	resID := model.NewID()
	seedResource(t, e, e.user, resID, "photo.png", "image/png", []byte("IMG"))

	resp, body := e.publicGet(e.publicClient(), "/resources/"+resID)
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/login" {
		t.Fatalf("unauthenticated fetch: status %d loc %q, want 303 /login",
			resp.StatusCode, resp.Header.Get("Location"))
	}
	if strings.Contains(body, "IMG") {
		t.Fatalf("unauthenticated fetch leaked the blob:\n%s", body)
	}
}

// TestResourceInvalidID: anything that is not exactly 32 lowercase hex is 404
// before touching the store.
func TestResourceInvalidID(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)

	for _, id := range []string{
		"abc123",                            // too short
		"ABCDEF0123456789ABCDEF0123456789",  // uppercase
		"zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz",  // non-hex
		"0123456789abcdef0123456789abcdef0", // 33 chars
		"..%2f..%2fetc%2fpasswd",            // garbage
	} {
		resp, _ := e.get("/resources/" + id)
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("id %q: status %d, want 404", id, resp.StatusCode)
		}
	}
}

// TestResourceWrongJopType: an item that exists under the requested jop id
// but is not a resource (here: a note) is 404 even when a blob row of the
// matching name exists.
func TestResourceWrongJopType(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Work", token)
	noteID := e.createNote(folderID, "Not a resource", "note body", token)

	// Even with a same-named blob present, the jop_type gate must refuse.
	if _, err := e.items.Save(context.Background(), e.user, ".resource/"+noteID, []byte("BLOB"), ""); err != nil {
		t.Fatal(err)
	}
	resp, _ := e.get("/resources/" + noteID)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("note id via /resources: status %d, want 404", resp.StatusCode)
	}
}

// TestResourceMissingBlobIs404: metadata without its ".resource/<id>" blob
// row (interrupted sync) is 404, not a 500.
func TestResourceMissingBlobIs404(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)

	resID := model.NewID()
	meta := []byte("orphan.png\n\nid: " + resID + "\nmime: image/png\ntype_: 4")
	if _, err := e.items.Save(context.Background(), e.user, resID+".md", meta, ""); err != nil {
		t.Fatal(err)
	}
	resp, _ := e.get("/resources/" + resID)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("meta-only resource: status %d, want 404", resp.StatusCode)
	}
}

// TestAttachmentFilename pins the sanitizer: header-breaking characters are
// stripped, leading dots removed, and an unusable title falls back to the id.
func TestAttachmentFilename(t *testing.T) {
	const id = "0123456789abcdef0123456789abcdef"
	cases := []struct{ title, want string }{
		{"report.pdf", "report.pdf"},
		{`ev"il\.pdf`, "evil.pdf"},
		{"...hidden", "hidden"},
		{"", id},
		{`"\;`, id},
		{"π–∅", id},
	}
	for _, tc := range cases {
		if got := attachmentFilename(tc.title, id); got != tc.want {
			t.Errorf("attachmentFilename(%q) = %q, want %q", tc.title, got, tc.want)
		}
	}
}
