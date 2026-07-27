package web

import (
	"bytes"
	"context"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"curtisanalytical.com/noplin/internal/audit"
	"curtisanalytical.com/noplin/internal/store"
)

// tinyPNG is a minimal valid 1x1 PNG, enough for http.DetectContentType to
// sniff it as image/png.
var tinyPNG = []byte{
	0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, // signature
	0x00, 0x00, 0x00, 0x0d, 'I', 'H', 'D', 'R',
	0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
	0x08, 0x06, 0x00, 0x00, 0x00, 0x1f, 0x15, 0xc4, 0x89,
	0x00, 0x00, 0x00, 0x0a, 'I', 'D', 'A', 'T',
	0x78, 0x9c, 0x63, 0x00, 0x01, 0x00, 0x00, 0x05, 0x00, 0x01,
	0x0d, 0x0a, 0x2d, 0xb4,
	0x00, 0x00, 0x00, 0x00, 'I', 'E', 'N', 'D', 0xae, 0x42, 0x60, 0x82,
}

// uploadBranding posts a multipart upload of content (named filename) to
// /admin/branding/{asset} using client c, returning the response (redirects
// not followed).
func (e *testEnv) uploadBranding(c *http.Client, asset, filename string, content []byte, csrf string) *http.Response {
	e.t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("csrf", csrf)
	fw, err := mw.CreateFormFile("file", filename)
	if err != nil {
		e.t.Fatal(err)
	}
	fw.Write(content)
	mw.Close()

	req, err := http.NewRequest(http.MethodPost, e.srv.URL+"/admin/branding/"+asset, &body)
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := c.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	resp.Body.Close()
	return resp
}

// TestBrandingDefaultAssets pins the no-upload baseline: both public asset
// routes (and the /favicon.ico alias) serve the embedded default SVG.
func TestBrandingDefaultAssets(t *testing.T) {
	e := newTestEnv(t)

	for _, path := range []string{"/branding/logo", "/branding/favicon", "/favicon.ico"} {
		resp, body := e.get(path)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: status %d", path, resp.StatusCode)
		}
		if ct := resp.Header.Get("Content-Type"); ct != "image/svg+xml" {
			t.Fatalf("%s: content-type = %q, want image/svg+xml", path, ct)
		}
		if !strings.Contains(body, "<svg") {
			t.Fatalf("%s: body does not look like SVG:\n%s", path, body)
		}
		if got := resp.Header.Get("Content-Security-Policy"); got != brandingAssetCSP {
			t.Fatalf("%s: CSP = %q, want %q", path, got, brandingAssetCSP)
		}
	}
}

// TestBrandingLogoUploadServeAndETag covers the admin upload happy path: 303
// on success, the asset then serves with the sniffed Content-Type, a strong
// ETag that 304s on a matching If-None-Match, and the cache-buster version
// bumping so pages relying on it pick up the change.
func TestBrandingLogoUploadServeAndETag(t *testing.T) {
	e := newTestEnv(t)
	e.login(adminEmail, adminPass)
	token := e.csrf()

	_, beforePage := e.get("/admin/settings")

	resp := e.uploadBranding(e.client, "logo", "logo.png", tinyPNG, token)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("upload status %d", resp.StatusCode)
	}

	getResp, _ := e.get("/branding/logo")
	if getResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /branding/logo status %d", getResp.StatusCode)
	}
	if ct := getResp.Header.Get("Content-Type"); ct != "image/png" {
		t.Fatalf("content-type = %q, want image/png", ct)
	}
	etag := getResp.Header.Get("ETag")
	if etag == "" {
		t.Fatal("no ETag on branding asset response")
	}

	// Matching If-None-Match -> 304.
	req, _ := http.NewRequest(http.MethodGet, e.srv.URL+"/branding/logo", nil)
	req.Header.Set("If-None-Match", etag)
	condResp, err := e.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	condResp.Body.Close()
	if condResp.StatusCode != http.StatusNotModified {
		t.Fatalf("conditional GET status = %d, want 304", condResp.StatusCode)
	}

	// The version cache-buster changed, so the admin settings page's preview
	// URL (and, by the same mechanism, layout.html's) picks up the new asset.
	_, afterPage := e.get("/admin/settings")
	if beforePage == afterPage {
		t.Fatal("admin settings page did not change after a logo upload (version not bumped?)")
	}
	if !strings.Contains(afterPage, "/branding/logo?v=") {
		t.Fatalf("admin settings page missing logo preview URL:\n%s", afterPage)
	}

	// The upload is audited.
	rows, err := e.st.Read().AuditPage(context.Background(),
		store.AuditFilter{Action: audit.BrandingChange, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) == 0 {
		t.Fatal("expected a branding.change audit row")
	}
}

// TestBrandingSVGLogoIsSanitized asserts an uploaded SVG carrying a <script>
// element is cleaned before it is stored: the stored/served bytes must never
// contain the script.
func TestBrandingSVGLogoIsSanitized(t *testing.T) {
	e := newTestEnv(t)
	e.login(adminEmail, adminPass)
	token := e.csrf()

	evilSVG := []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 10 10">` +
		`<script>alert(1)</script><rect width="10" height="10" fill="red"/></svg>`)

	resp := e.uploadBranding(e.client, "logo", "logo.svg", evilSVG, token)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("upload status %d", resp.StatusCode)
	}

	getResp, body := e.get("/branding/logo")
	if getResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /branding/logo status %d", getResp.StatusCode)
	}
	if ct := getResp.Header.Get("Content-Type"); ct != "image/svg+xml" {
		t.Fatalf("content-type = %q, want image/svg+xml", ct)
	}
	if strings.Contains(body, "<script") {
		t.Fatalf("stored logo still contains <script>:\n%s", body)
	}
	if !strings.Contains(body, "<rect") {
		t.Fatalf("sanitization dropped the benign content too:\n%s", body)
	}
}

// TestBrandingUploadRejectsUnknownType asserts a file that is neither an
// allowed raster type nor parseable as SVG is rejected with a flash message,
// leaving the stored blob untouched.
func TestBrandingUploadRejectsUnknownType(t *testing.T) {
	e := newTestEnv(t)
	e.login(adminEmail, adminPass)
	token := e.csrf()

	// The WebM signature bytes: DetectContentType classifies this as
	// video/webm, which is neither a raster image nor a text-like sniff
	// worth attempting as SVG.
	webmish := append([]byte{0x1a, 0x45, 0xdf, 0xa3}, bytes.Repeat([]byte{0x00}, 64)...)

	resp := e.uploadBranding(e.client, "logo", "video.webm", webmish, token)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("upload status %d", resp.StatusCode)
	}
	if !hasFlash(e, resp, "Unsupported file type") {
		t.Fatal("expected an 'unsupported file type' flash")
	}

	blob, err := e.st.Read().SettingBlobGet(context.Background(), "branding.logo")
	if err != nil {
		t.Fatal(err)
	}
	if blob != nil {
		t.Fatal("rejected upload must not be stored")
	}
}

// TestBrandingUploadRejectsRandomBytes covers the other flavor of garbage
// upload: content that sniffs as a text-like type (so it is attempted as
// SVG) but fails to parse as well-formed XML at all.
func TestBrandingUploadRejectsRandomBytes(t *testing.T) {
	e := newTestEnv(t)
	e.login(adminEmail, adminPass)
	token := e.csrf()

	garbage := []byte("this is just some random plain text, not a real image at all")
	resp := e.uploadBranding(e.client, "logo", "random.bin", garbage, token)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("upload status %d", resp.StatusCode)
	}
	if !hasFlash(e, resp, "Invalid SVG") {
		t.Fatal("expected an 'invalid SVG' flash for unparseable text content")
	}
	blob, err := e.st.Read().SettingBlobGet(context.Background(), "branding.logo")
	if err != nil {
		t.Fatal(err)
	}
	if blob != nil {
		t.Fatal("rejected upload must not be stored")
	}
}

// TestBrandingUploadRejectsOversize asserts the app-level 512 KiB logo cap is
// enforced cleanly (a flash, not a raw 413 page), and nothing is stored.
func TestBrandingUploadRejectsOversize(t *testing.T) {
	e := newTestEnv(t)
	e.login(adminEmail, adminPass)
	token := e.csrf()

	oversized := bytes.Repeat([]byte{0x41}, (512<<10)+1024)
	resp := e.uploadBranding(e.client, "logo", "big.png", oversized, token)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("oversize upload status = %d, want 303 (clean flash rejection)", resp.StatusCode)
	}
	if !hasFlash(e, resp, "512 KiB") {
		t.Fatal("expected a flash naming the 512 KiB logo cap")
	}
	blob, err := e.st.Read().SettingBlobGet(context.Background(), "branding.logo")
	if err != nil {
		t.Fatal(err)
	}
	if blob != nil {
		t.Fatal("oversize upload must not be stored")
	}
}

// TestBrandingUploadForbiddenForNonAdmin asserts the admin-only gate applies
// to the branding upload routes like every other /admin/* route.
func TestBrandingUploadForbiddenForNonAdmin(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()

	resp := e.uploadBranding(e.client, "logo", "logo.png", tinyPNG, token)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("non-admin upload status = %d, want 403", resp.StatusCode)
	}
}

// TestBrandingAppNameOverride covers the retitle wiring end to end: setting
// branding.app_name changes the authenticated layout's title/brand text and
// the public share page's footer credit, and resetting restores "Noplin".
func TestBrandingAppNameOverride(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Work", token)
	noteID := e.createNote(folderID, "Public Note", "hello", token)
	e.postForm("/notes/"+noteID+"/publish", url.Values{"csrf": {token}, "expiry": {"never"}})
	share, err := e.st.Read().ShareByNote(context.Background(), e.userID, noteID)
	if err != nil || share == nil {
		t.Fatalf("share not created: %v", err)
	}

	// Baseline: default app name everywhere.
	_, page := e.get("/notebooks")
	if !strings.Contains(page, "Noplin") {
		t.Fatalf("default brand missing from layout:\n%s", page)
	}
	pub := e.publicClient()
	_, pbody := e.publicGet(pub, "/shares/"+share.ID)
	if !strings.Contains(pbody, "Published with Noplin") {
		t.Fatalf("default public footer wrong:\n%s", pbody)
	}

	// Admin sets a custom app name.
	e.login(adminEmail, adminPass)
	adminToken := e.csrf()
	resp := e.postForm("/admin/settings/branding.app_name", url.Values{"value": {"LabNotes"}, "csrf": {adminToken}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("set app name status %d", resp.StatusCode)
	}

	_, page = e.get("/notebooks")
	if !strings.Contains(page, "LabNotes") {
		t.Fatalf("custom app name missing from layout:\n%s", page)
	}
	if strings.Contains(page, "<title>Notebooks · Noplin</title>") {
		t.Fatalf("layout title still shows the default name:\n%s", page)
	}
	_, pbody = e.publicGet(pub, "/shares/"+share.ID)
	if !strings.Contains(pbody, "Published with LabNotes") {
		t.Fatalf("public footer did not pick up custom app name:\n%s", pbody)
	}

	// Reset restores the default everywhere.
	resp = e.postForm("/admin/settings/branding.app_name", url.Values{"action": {"reset"}, "csrf": {adminToken}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("reset app name status %d", resp.StatusCode)
	}
	_, page = e.get("/notebooks")
	if !strings.Contains(page, "Noplin") || strings.Contains(page, "LabNotes") {
		t.Fatalf("app name not restored to default after reset:\n%s", page)
	}
	_, pbody = e.publicGet(pub, "/shares/"+share.ID)
	if !strings.Contains(pbody, "Published with Noplin") {
		t.Fatalf("public footer not restored after reset:\n%s", pbody)
	}
}

// TestBrandingResetLogo covers the reset endpoint: after an upload, resetting
// deletes the stored blob and the public route falls back to the default SVG.
func TestBrandingResetLogo(t *testing.T) {
	e := newTestEnv(t)
	e.login(adminEmail, adminPass)
	token := e.csrf()

	resp := e.uploadBranding(e.client, "logo", "logo.png", tinyPNG, token)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("upload status %d", resp.StatusCode)
	}
	if blob, _ := e.st.Read().SettingBlobGet(context.Background(), "branding.logo"); blob == nil {
		t.Fatal("precondition: logo should be stored after upload")
	}

	resp = e.postForm("/admin/branding/logo/reset", url.Values{"csrf": {token}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("reset status %d", resp.StatusCode)
	}
	if blob, _ := e.st.Read().SettingBlobGet(context.Background(), "branding.logo"); blob != nil {
		t.Fatal("logo blob should be deleted after reset")
	}

	getResp, _ := e.get("/branding/logo")
	if ct := getResp.Header.Get("Content-Type"); ct != "image/svg+xml" {
		t.Fatalf("after reset content-type = %q, want the default image/svg+xml", ct)
	}
}

// hasFlash checks whether the redirect response resp carries a flash cookie
// whose (URL-decoded) value contains want.
func hasFlash(e *testEnv, resp *http.Response, want string) bool {
	e.t.Helper()
	for _, c := range resp.Cookies() {
		if c.Name != flashCookie {
			continue
		}
		v, err := url.QueryUnescape(c.Value)
		if err != nil {
			continue
		}
		if strings.Contains(v, want) {
			return true
		}
	}
	return false
}
