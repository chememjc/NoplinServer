// Branding: serving the (optionally admin-uploaded) logo/favicon and
// app-name override, and the admin upload/reset endpoints that manage them.
//
// Storage: the two binary assets live in model.SettingBlob rows ("branding.logo"
// / "branding.favicon"), keyed the same way the settings table is. Absent a
// stored blob, the embedded default SVG ships instead — the product never
// renders with a missing logo/favicon. The app name is a plain string setting
// (settings.BrandingAppName) with "Noplin" as its config-less default.
package web

import (
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"curtisanalytical.com/noplin/internal/audit"
	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/settings"
	"curtisanalytical.com/noplin/internal/store"
	"curtisanalytical.com/noplin/internal/svgclean"
)

// defaultLogoSVG and defaultFaviconSVG are read once from the embedded static
// FS at process start. A failure here is a packaging bug (the files are
// go:embed'd alongside the rest of static/), so it panics rather than
// degrading silently into a 500 on every branding asset request.
var (
	defaultLogoSVG    = mustReadStatic("static/branding/default-logo.svg")
	defaultFaviconSVG = mustReadStatic("static/branding/default-favicon.svg")
)

func mustReadStatic(name string) []byte {
	b, err := staticFS.ReadFile(name)
	if err != nil {
		panic("web: embedded branding default missing: " + name + ": " + err.Error())
	}
	return b
}

// brandingAssetCSP is applied to /branding/* and /favicon.ico responses in
// place of the app-wide CSP: a directly-navigated SVG document renders as its
// own top-level browsing context, not merely an <img>, so it gets a policy of
// its own rather than inheriting the HTML page policy.
//
// No style-src is needed at all, let alone 'unsafe-inline': svgclean.Clean
// strips both <style> elements and inline style="" attributes from anything
// an admin uploads (see cleanAttrs/dropAlways in internal/svgclean), and the
// two bundled defaults use only presentation attributes (fill/stroke/...),
// never a style attribute. default-src 'none' alone is airtight — an SVG that
// can carry neither <script> (also stripped) nor any styling that reaches
// outside the document has nothing left to do but draw shapes.
const brandingAssetCSP = "default-src 'none'"

// appName returns the product name shown throughout the UI: the admin
// override if set, else "Noplin".
func (h *Handler) appName() string {
	return h.settings.String(settings.BrandingAppName, "Noplin")
}

// --- public asset serving ---------------------------------------------------

func (h *Handler) handleBrandingLogo(w http.ResponseWriter, r *http.Request) {
	h.serveBrandingAsset(w, r, "branding.logo", defaultLogoSVG, "image/svg+xml")
}

func (h *Handler) handleBrandingFavicon(w http.ResponseWriter, r *http.Request) {
	h.serveBrandingAsset(w, r, "branding.favicon", defaultFaviconSVG, "image/svg+xml")
}

// serveBrandingAsset serves a stored branding blob, or defaultContent when
// none is stored. It is deliberately unauthenticated: the login page (and
// every page's <head>) renders these before any session exists.
func (h *Handler) serveBrandingAsset(w http.ResponseWriter, r *http.Request, key string, defaultContent []byte, defaultMime string) {
	blob, err := h.st.Read().SettingBlobGet(r.Context(), key)
	if err != nil {
		h.log.Error("web: branding asset lookup failed", "key", key, "err", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	content, mime, updated := defaultContent, defaultMime, int64(0)
	if blob != nil {
		content, mime, updated = blob.Content, blob.Mime, blob.UpdatedTime
	}
	// Strong ETag keyed on the upload/reset time: a reset reverts to
	// updated=0, which round-trips to the same "0" tag every time the default
	// is in effect, and every new upload gets a fresh tag.
	etag := fmt.Sprintf(`"%d"`, updated)

	// Override the app-wide CSP the global middleware already set; see
	// brandingAssetCSP's doc comment for why a stricter, standalone policy
	// applies here. X-Content-Type-Options/Referrer-Policy from ServeHTTP
	// stay as-is; they need no branding-specific override.
	w.Header().Set("Content-Security-Policy", brandingAssetCSP)
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.Header().Set("ETag", etag)
	if inm := r.Header.Get("If-None-Match"); inm != "" && inm == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", mime)
	w.WriteHeader(http.StatusOK)
	w.Write(content)
}

// --- admin upload / reset ---------------------------------------------------

// brandingAssetDef describes one uploadable branding asset.
type brandingAssetDef struct {
	BlobKey    string // model.SettingBlob key
	VersionKey string // settings key bumped on each change (cache-buster)
	MaxBytes   int64
	MaxLabel   string // human label for the cap, shown in flash messages
	Name       string // display name ("Logo" / "Favicon")
}

var brandingAssets = map[string]brandingAssetDef{
	"logo": {
		BlobKey: "branding.logo", VersionKey: settings.BrandingLogoVersion,
		MaxBytes: 512 << 10, MaxLabel: "512 KiB", Name: "Logo",
	},
	"favicon": {
		BlobKey: "branding.favicon", VersionKey: settings.BrandingFaviconVersion,
		MaxBytes: 128 << 10, MaxLabel: "128 KiB", Name: "Favicon",
	},
}

// brandingRasterMimes are accepted verbatim (sniffed, not trusted from the
// upload's declared Content-Type).
var brandingRasterMimes = map[string]bool{
	"image/png":  true,
	"image/jpeg": true,
	"image/webp": true,
}

// brandingIconMimes are additionally accepted for the favicon slot only.
var brandingIconMimes = map[string]bool{
	"image/x-icon":             true,
	"image/vnd.microsoft.icon": true,
}

// brandingTextLikeMimes are the sniff outcomes worth attempting as SVG: an
// SVG document with no XML declaration and no leading comment sniffs as
// text/plain, one starting "<?xml" sniffs as text/xml, one starting with an
// HTML-signature-like "<!--" comment sniffs as text/html, and DetectContentType
// falls back to application/octet-stream for content it cannot otherwise
// classify. None of these are trusted as SVG on the sniff alone — svgclean.Clean
// is the actual gate; a payload that is not well-formed, single-root SVG XML
// is rejected there regardless of what it sniffed as.
var brandingTextLikeMimes = map[string]bool{
	"text/xml":                 true,
	"text/plain":               true,
	"text/html":                true,
	"application/octet-stream": true,
}

func (h *Handler) handleAdminBrandingUpload(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	asset := r.PathValue("asset")
	def, ok := brandingAssets[asset]
	if !ok {
		h.notFound(w, r, "Unknown branding asset.")
		return
	}

	file, _, err := r.FormFile("file")
	if err != nil {
		h.setFlash(w, "Please choose a file to upload.")
		http.Redirect(w, r, "/admin/settings", http.StatusSeeOther)
		return
	}
	defer file.Close()

	// Read at most MaxBytes+1: enough to detect an oversize upload without
	// ever buffering more than one byte past the cap. This is an app-level
	// cap tighter than security.max_web_request_size, and is reported as an
	// ordinary flash rather than the framework's 413 page.
	data, err := io.ReadAll(io.LimitReader(file, def.MaxBytes+1))
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	if int64(len(data)) > def.MaxBytes {
		h.setFlash(w, def.Name+" must be "+def.MaxLabel+" or smaller.")
		http.Redirect(w, r, "/admin/settings", http.StatusSeeOther)
		return
	}
	if len(data) == 0 {
		h.setFlash(w, "The uploaded file is empty.")
		http.Redirect(w, r, "/admin/settings", http.StatusSeeOther)
		return
	}

	sniffLen := len(data)
	if sniffLen > 512 {
		sniffLen = 512
	}
	sniff := http.DetectContentType(data[:sniffLen])
	if i := strings.IndexByte(sniff, ';'); i >= 0 {
		sniff = sniff[:i]
	}
	sniff = strings.TrimSpace(sniff)

	var finalMime string
	var finalContent []byte
	switch {
	case brandingRasterMimes[sniff]:
		finalMime, finalContent = sniff, data
	case asset == "favicon" && brandingIconMimes[sniff]:
		finalMime, finalContent = sniff, data
	case brandingTextLikeMimes[sniff]:
		cleaned, cerr := svgclean.Clean(data, int(def.MaxBytes))
		if cerr != nil {
			h.setFlash(w, "Invalid SVG upload: "+cerr.Error())
			http.Redirect(w, r, "/admin/settings", http.StatusSeeOther)
			return
		}
		finalMime, finalContent = "image/svg+xml", cleaned
	default:
		h.setFlash(w, "Unsupported file type ("+sniff+"). Allowed: PNG, JPEG, WebP, or SVG.")
		http.Redirect(w, r, "/admin/settings", http.StatusSeeOther)
		return
	}

	updated := h.now()
	blob := &model.SettingBlob{Key: def.BlobKey, Mime: finalMime, Content: finalContent, UpdatedTime: updated}
	if err := h.st.WriteTx(r.Context(), func(q store.Q) error {
		return q.SettingBlobSet(r.Context(), blob)
	}); err != nil {
		h.serverError(w, r, err)
		return
	}
	if err := h.settings.SetString(r.Context(), def.VersionKey, strconv.FormatInt(updated, 10)); err != nil {
		h.serverError(w, r, err)
		return
	}
	h.audit.Record(r.Context(), user, "", audit.BrandingChange, asset,
		fmt.Sprintf("mime=%s size=%d", finalMime, len(finalContent)), h.clientIP(r))
	h.setFlash(w, def.Name+" updated.")
	http.Redirect(w, r, "/admin/settings", http.StatusSeeOther)
}

func (h *Handler) handleAdminBrandingReset(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	asset := r.PathValue("asset")
	def, ok := brandingAssets[asset]
	if !ok {
		h.notFound(w, r, "Unknown branding asset.")
		return
	}
	if err := h.st.WriteTx(r.Context(), func(q store.Q) error {
		return q.SettingBlobDelete(r.Context(), def.BlobKey)
	}); err != nil {
		h.serverError(w, r, err)
		return
	}
	if err := h.settings.Delete(r.Context(), def.VersionKey); err != nil {
		h.serverError(w, r, err)
		return
	}
	h.audit.Record(r.Context(), user, "", audit.BrandingChange, asset, "reset to default", h.clientIP(r))
	h.setFlash(w, def.Name+" reset to default.")
	http.Redirect(w, r, "/admin/settings", http.StatusSeeOther)
}

// --- app-name setting validation --------------------------------------------

// maxAppNameRunes bounds the app-name override shown in page titles, the nav
// brand link, and email subjects.
const maxAppNameRunes = 64

// validateAppName trims and validates an admin-submitted app name. An empty
// result after trimming is valid input (it means "reset to default"), not an
// error — the caller decides what to do with it.
func validateAppName(raw string) (string, error) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return "", nil
	}
	if utf8.RuneCountInString(v) > maxAppNameRunes {
		return "", fmt.Errorf("must be %d characters or fewer", maxAppNameRunes)
	}
	for _, r := range v {
		if unicode.IsControl(r) {
			return "", fmt.Errorf("must not contain control characters")
		}
	}
	return v, nil
}
