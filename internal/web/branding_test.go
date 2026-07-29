package web

import (
	"bytes"
	"context"
	"fmt"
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

	// The upload landed in slot 1 and the settings page's gallery now shows
	// its (admin-only) thumbnail URL.
	_, afterPage := e.get("/admin/settings")
	if beforePage == afterPage {
		t.Fatal("admin settings page did not change after a logo upload")
	}
	if !strings.Contains(afterPage, "/admin/branding/logo/slot/1?v=") {
		t.Fatalf("admin settings page missing slot-1 thumbnail URL:\n%s", afterPage)
	}
	if blob, _ := e.st.Read().SettingBlobGet(context.Background(), "branding.logo.1"); blob == nil {
		t.Fatal("upload should be stored under branding.logo.1")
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

	if metas, _ := e.st.Read().SettingBlobList(context.Background(), "branding.logo."); len(metas) != 0 {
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
	if metas, _ := e.st.Read().SettingBlobList(context.Background(), "branding.logo."); len(metas) != 0 {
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
	if metas, _ := e.st.Read().SettingBlobList(context.Background(), "branding.logo."); len(metas) != 0 {
		t.Fatal("oversize upload must not be stored")
	}
}

// TestBrandingUploadForbiddenForNonAdmin asserts the admin-only gate applies
// to every branding mutation route like the rest of /admin/*.
func TestBrandingUploadForbiddenForNonAdmin(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()

	resp := e.uploadBranding(e.client, "logo", "logo.png", tinyPNG, token)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("non-admin upload status = %d, want 403", resp.StatusCode)
	}
	resp = e.postForm("/admin/branding/logo/select", url.Values{"csrf": {token}, "item": {"default"}})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("non-admin select status = %d, want 403", resp.StatusCode)
	}
	resp = e.postForm("/admin/branding/logo/slot/1/delete", url.Values{"csrf": {token}})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("non-admin slot delete status = %d, want 403", resp.StatusCode)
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

// TestBrandingSelectDefault replaces the old reset flow: selecting the
// default item makes the public route serve the embedded SVG again, but —
// unlike the removed reset endpoint — the uploaded slot survives for later
// re-selection.
func TestBrandingSelectDefault(t *testing.T) {
	e := newTestEnv(t)
	e.login(adminEmail, adminPass)
	token := e.csrf()

	resp := e.uploadBranding(e.client, "logo", "logo.png", tinyPNG, token)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("upload status %d", resp.StatusCode)
	}
	if ct := mustGetHeader(e, "/branding/logo", "Content-Type"); ct != "image/png" {
		t.Fatalf("after upload content-type = %q, want image/png", ct)
	}

	resp = e.postForm("/admin/branding/logo/select", url.Values{"csrf": {token}, "item": {"default"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("select default status %d", resp.StatusCode)
	}
	if ct := mustGetHeader(e, "/branding/logo", "Content-Type"); ct != "image/svg+xml" {
		t.Fatalf("after selecting default content-type = %q, want image/svg+xml", ct)
	}
	if blob, _ := e.st.Read().SettingBlobGet(context.Background(), "branding.logo.1"); blob == nil {
		t.Fatal("selecting the default must not delete the uploaded slot")
	}
}

// TestBrandingSlotFillAndOverwrite covers the pool rules: uploads fill slots
// 1..5 in order (auto-selecting each), a 6th upload overwrites the selected
// slot, and with the pool full and a default selected uploads are refused.
func TestBrandingSlotFillAndOverwrite(t *testing.T) {
	e := newTestEnv(t)
	e.login(adminEmail, adminPass)
	token := e.csrf()

	svg := func(width int) []byte {
		return []byte(fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 10 10">`+
			`<rect width="%d" height="10" fill="red"/></svg>`, width))
	}
	for i := 1; i <= 5; i++ {
		resp := e.uploadBranding(e.client, "logo", "logo.svg", svg(i), token)
		if resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("upload %d status %d", i, resp.StatusCode)
		}
	}
	ctx := context.Background()
	for i := 1; i <= 5; i++ {
		blob, _ := e.st.Read().SettingBlobGet(ctx, fmt.Sprintf("branding.logo.%d", i))
		if blob == nil {
			t.Fatalf("slot %d should be filled", i)
		}
		if want := fmt.Sprintf(`width="%d"`, i); !strings.Contains(string(blob.Content), want) {
			t.Fatalf("slot %d holds the wrong upload (missing %s)", i, want)
		}
	}
	// The last upload auto-selected slot 5, so a 6th upload overwrites it.
	resp := e.uploadBranding(e.client, "logo", "logo.svg", svg(99), token)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("6th upload status %d", resp.StatusCode)
	}
	blob5, _ := e.st.Read().SettingBlobGet(ctx, "branding.logo.5")
	if blob5 == nil || !strings.Contains(string(blob5.Content), `width="99"`) {
		t.Fatal("6th upload should have overwritten selected slot 5")
	}
	blob1, _ := e.st.Read().SettingBlobGet(ctx, "branding.logo.1")
	if blob1 == nil || !strings.Contains(string(blob1.Content), `width="1"`) {
		t.Fatal("overwrite must not touch non-selected slots")
	}

	// Full pool + default selected: the upload is refused and nothing changes.
	e.postForm("/admin/branding/logo/select", url.Values{"csrf": {token}, "item": {"default"}})
	resp = e.uploadBranding(e.client, "logo", "logo.svg", svg(123), token)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("pool-full upload status %d", resp.StatusCode)
	}
	if !hasFlash(e, resp, "slots are in use") {
		t.Fatal("expected a pool-full flash")
	}
	blob5, _ = e.st.Read().SettingBlobGet(ctx, "branding.logo.5")
	if !strings.Contains(string(blob5.Content), `width="99"`) {
		t.Fatal("refused upload must not modify any slot")
	}
	_, page := e.get("/admin/settings")
	if !strings.Contains(page, "All 5 slots are full and a default is selected") {
		t.Fatalf("settings page should explain the disabled upload button:\n%s", page)
	}
}

// TestBrandingSelectSlotAndETag pins the cache-correctness rule: changing the
// selection must change the public ETag even though no blob was written, and
// re-selecting the active item must NOT change it.
func TestBrandingSelectSlotAndETag(t *testing.T) {
	e := newTestEnv(t)
	e.login(adminEmail, adminPass)
	token := e.csrf()

	svgUpload := []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 10 10"><rect width="10" height="10"/></svg>`)
	e.uploadBranding(e.client, "logo", "a.svg", svgUpload, token) // slot 1
	e.uploadBranding(e.client, "logo", "b.png", tinyPNG, token)   // slot 2, active

	oldETag := mustGetHeader(e, "/branding/logo", "ETag")
	if ct := mustGetHeader(e, "/branding/logo", "Content-Type"); ct != "image/png" {
		t.Fatalf("active should be slot 2 (png), got %q", ct)
	}

	resp := e.postForm("/admin/branding/logo/select", url.Values{"csrf": {token}, "item": {"1"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("select slot 1 status %d", resp.StatusCode)
	}
	if ct := mustGetHeader(e, "/branding/logo", "Content-Type"); ct != "image/svg+xml" {
		t.Fatalf("after select content-type = %q, want image/svg+xml", ct)
	}
	// A conditional GET with the pre-select ETag must be a full 200: the
	// selection changed what the URL serves, so caches must not keep the old
	// body.
	req, _ := http.NewRequest(http.MethodGet, e.srv.URL+"/branding/logo", nil)
	req.Header.Set("If-None-Match", oldETag)
	condResp, err := e.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	condResp.Body.Close()
	if condResp.StatusCode != http.StatusOK {
		t.Fatalf("stale-ETag conditional GET = %d, want 200 (version must bump on select)", condResp.StatusCode)
	}

	// Re-selecting the already-active item is a no-op: ETag stays put.
	etagBefore := mustGetHeader(e, "/branding/logo", "ETag")
	e.postForm("/admin/branding/logo/select", url.Values{"csrf": {token}, "item": {"1"}})
	if etagAfter := mustGetHeader(e, "/branding/logo", "ETag"); etagAfter != etagBefore {
		t.Fatalf("no-op re-select changed the ETag: %s -> %s", etagBefore, etagAfter)
	}
}

// TestBrandingAltDefault covers the cross-listed default: selecting
// "alt-default" on the logo serves the favicon's embedded SVG.
func TestBrandingAltDefault(t *testing.T) {
	e := newTestEnv(t)
	e.login(adminEmail, adminPass)
	token := e.csrf()

	resp := e.postForm("/admin/branding/logo/select", url.Values{"csrf": {token}, "item": {"alt-default"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("select alt-default status %d", resp.StatusCode)
	}
	getResp, body := e.get("/branding/logo")
	if ct := getResp.Header.Get("Content-Type"); ct != "image/svg+xml" {
		t.Fatalf("content-type = %q, want image/svg+xml", ct)
	}
	if body != string(defaultFaviconSVG) {
		t.Fatal("logo with alt-default selected should serve the embedded default favicon")
	}
	if etag := getResp.Header.Get("ETag"); etag == `"0"` {
		t.Fatal("selecting alt-default must bump the version away from the default's \"0\" tag")
	}
}

// TestBrandingDeleteSlot covers both delete flavors: removing a non-active
// slot changes nothing public, removing the active slot reverts the asset to
// its default and invalidates caches.
func TestBrandingDeleteSlot(t *testing.T) {
	e := newTestEnv(t)
	e.login(adminEmail, adminPass)
	token := e.csrf()

	svgUpload := []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 10 10"><rect width="10" height="10"/></svg>`)
	e.uploadBranding(e.client, "logo", "a.svg", svgUpload, token) // slot 1
	e.uploadBranding(e.client, "logo", "b.png", tinyPNG, token)   // slot 2, active

	etagBefore := mustGetHeader(e, "/branding/logo", "ETag")
	resp := e.postForm("/admin/branding/logo/slot/1/delete", url.Values{"csrf": {token}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("delete slot 1 status %d", resp.StatusCode)
	}
	if blob, _ := e.st.Read().SettingBlobGet(context.Background(), "branding.logo.1"); blob != nil {
		t.Fatal("slot 1 blob should be gone")
	}
	if ct := mustGetHeader(e, "/branding/logo", "Content-Type"); ct != "image/png" {
		t.Fatalf("deleting a non-active slot must not change the served asset, got %q", ct)
	}
	if etag := mustGetHeader(e, "/branding/logo", "ETag"); etag != etagBefore {
		t.Fatalf("deleting a non-active slot must not bump the version: %s -> %s", etagBefore, etag)
	}

	// Deleting the active slot reverts to the default and bumps the version.
	resp = e.postForm("/admin/branding/logo/slot/2/delete", url.Values{"csrf": {token}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("delete slot 2 status %d", resp.StatusCode)
	}
	if ct := mustGetHeader(e, "/branding/logo", "Content-Type"); ct != "image/svg+xml" {
		t.Fatalf("after deleting the active slot content-type = %q, want the default image/svg+xml", ct)
	}
	if etag := mustGetHeader(e, "/branding/logo", "ETag"); etag == etagBefore {
		t.Fatal("deleting the active slot must bump the version")
	}
	if _, ok, _ := e.st.Read().SettingGet(context.Background(), "branding.logo.active"); ok {
		t.Fatal("active key should be cleared after deleting the active slot")
	}
}

// TestBrandingInvalidItems locks down the input validation: out-of-range or
// malformed identifiers 404, empty slots cannot be selected, defaults cannot
// be deleted (no route), and the removed reset endpoint stays gone.
func TestBrandingInvalidItems(t *testing.T) {
	e := newTestEnv(t)
	e.login(adminEmail, adminPass)
	token := e.csrf()

	for _, item := range []string{"6", "0", "01", "bogus", "-1", "../../x"} {
		resp := e.postForm("/admin/branding/logo/select", url.Values{"csrf": {token}, "item": {item}})
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("select item=%q status = %d, want 404", item, resp.StatusCode)
		}
	}
	resp := e.postForm("/admin/branding/logo/select", url.Values{"csrf": {token}, "item": {"3"}})
	if resp.StatusCode != http.StatusSeeOther || !hasFlash(e, resp, "empty") {
		t.Fatalf("selecting an empty slot: status %d, want 303 with an 'empty' flash", resp.StatusCode)
	}
	for _, n := range []string{"0", "6", "default"} {
		resp := e.postForm("/admin/branding/logo/slot/"+n+"/delete", url.Values{"csrf": {token}})
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("delete slot %q status = %d, want 404", n, resp.StatusCode)
		}
	}
	resp = e.postForm("/admin/branding/logo/reset", url.Values{"csrf": {token}})
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("removed reset route status = %d, want 404", resp.StatusCode)
	}
	resp = e.uploadBranding(e.client, "wallpaper", "x.png", tinyPNG, token)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown asset upload status = %d, want 404", resp.StatusCode)
	}
}

// TestBrandingSlotPreview asserts slot thumbnails are admin-only (they are
// unpublished material), carry the locked-down CSP and private cacheability,
// and 404 on empty slots.
func TestBrandingSlotPreview(t *testing.T) {
	e := newTestEnv(t)
	e.login(adminEmail, adminPass)
	token := e.csrf()
	e.uploadBranding(e.client, "logo", "logo.png", tinyPNG, token)

	// Anonymous client: must not get the image.
	pub := e.publicClient()
	resp, _ := e.publicGet(pub, "/admin/branding/logo/slot/1")
	if resp.StatusCode == http.StatusOK {
		t.Fatal("slot preview must not be served to anonymous clients")
	}

	// Admin: served with the stored MIME, branding CSP, private caching.
	getResp, _ := e.get("/admin/branding/logo/slot/1")
	if getResp.StatusCode != http.StatusOK {
		t.Fatalf("admin slot preview status %d", getResp.StatusCode)
	}
	if ct := getResp.Header.Get("Content-Type"); ct != "image/png" {
		t.Fatalf("preview content-type = %q, want image/png", ct)
	}
	if csp := getResp.Header.Get("Content-Security-Policy"); csp != brandingAssetCSP {
		t.Fatalf("preview CSP = %q, want %q", csp, brandingAssetCSP)
	}
	if cc := getResp.Header.Get("Cache-Control"); !strings.Contains(cc, "private") {
		t.Fatalf("preview Cache-Control = %q, want private", cc)
	}

	getResp, _ = e.get("/admin/branding/logo/slot/2")
	if getResp.StatusCode != http.StatusNotFound {
		t.Fatalf("empty slot preview status = %d, want 404", getResp.StatusCode)
	}
}

// mustGetHeader GETs path with the logged-in client and returns the named
// response header.
func mustGetHeader(e *testEnv, path, header string) string {
	e.t.Helper()
	resp, _ := e.get(path)
	if resp.StatusCode != http.StatusOK {
		e.t.Fatalf("GET %s status %d", path, resp.StatusCode)
	}
	return resp.Header.Get(header)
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
