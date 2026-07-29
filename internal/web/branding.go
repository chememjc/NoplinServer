// Branding: serving the (optionally admin-uploaded) logo/favicon and
// app-name override, and the admin gallery endpoints that manage them.
//
// Storage: each asset (logo, favicon) owns up to brandingMaxSlots uploaded
// images kept side by side in model.SettingBlob rows ("branding.logo.1" ..
// "branding.logo.5" and likewise for the favicon), plus a text setting
// ("branding.<asset>.active") recording which item is live: "default" (the
// asset's own embedded SVG, also the meaning when the key is absent),
// "alt-default" (the OTHER asset's embedded SVG), or a slot number. Absent or
// dangling selections fall back to the embedded default — the product never
// renders with a missing logo/favicon. The app name is a plain string setting
// (settings.BrandingAppName) with "Noplin" as its config-less default.
//
// Security invariants for the multi-slot scheme: blob keys are built only
// from the hardcoded per-asset prefix plus a slot number that
// brandingSlotNum has validated (exactly "1".."5"), so no request input can
// name an arbitrary setting_blobs row; every stored image passed the
// sniff/sanitize pipeline in handleAdminBrandingUpload; and everything but
// the two public active-asset URLs sits behind adminOnly + CSRF.
package web

import (
	"context"
	"errors"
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

// brandingAssetCSP is applied to /branding/*, /favicon.ico and admin slot
// preview responses in place of the app-wide CSP: a directly-navigated SVG
// document renders as its own top-level browsing context, not merely an
// <img>, so it gets a policy of its own rather than inheriting the HTML page
// policy.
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

// bumpBrandingVersion advances an asset's cache-buster/ETag version. The
// value is a unix-ms timestamp, but strictly monotonic: two public-visible
// changes inside the same millisecond must still produce distinct versions,
// or the second change hides behind the first's ETag until the next bump.
func (h *Handler) bumpBrandingVersion(ctx context.Context, key string) error {
	v := h.now()
	if cur, err := strconv.ParseInt(h.settings.String(key, "0"), 10, 64); err == nil && cur >= v {
		v = cur + 1
	}
	return h.settings.SetString(ctx, key, strconv.FormatInt(v, 10))
}

// --- asset definitions ------------------------------------------------------

// brandingMaxSlots is the number of upload slots each asset keeps alongside
// the two fixed default items. It also bounds total branding storage:
// 5×512 KiB of logos plus 5×128 KiB of favicons.
const brandingMaxSlots = 5

// brandingAssetDef describes one branding asset and its gallery.
type brandingAssetDef struct {
	Slug       string // path segment and settings-key stem ("logo"/"favicon")
	Name       string // display name ("Logo" / "Favicon")
	SlotPrefix string // setting_blobs key prefix, e.g. "branding.logo."
	ActiveKey  string // settings key holding the active item id
	VersionKey string // settings key bumped on each public-visible change (ETag/cache-buster)
	MaxBytes   int64
	MaxLabel   string // human label for the cap, shown in flash messages
	Accept     string // <input type=file accept=...> value
	Hint       string // formats-and-cap hint shown on the settings page

	DefaultContent    []byte // the asset's own embedded default SVG
	DefaultStatic     string // public /static path of that SVG (gallery thumbnail)
	AltDefaultContent []byte // the OTHER asset's embedded default SVG
	AltDefaultStatic  string
	AltDefaultLabel   string // "Default favicon" in the logo gallery, and vice versa
}

// slotKey returns the setting_blobs key for slot n. Callers must only pass n
// obtained from brandingSlotNum, keeping every reachable key inside the
// asset's own prefix.
func (d brandingAssetDef) slotKey(n int) string {
	return d.SlotPrefix + strconv.Itoa(n)
}

// brandingSlotNum parses a slot identifier. Deliberately strict — exactly one
// byte, '1'..'5' — so "01", " 1", "+1" and friends are rejected and slot
// numbers taken from request input can never address anything outside the
// gallery's own keys.
func brandingSlotNum(s string) (int, bool) {
	if len(s) == 1 && s[0] >= '1' && s[0] <= '0'+brandingMaxSlots {
		return int(s[0] - '0'), true
	}
	return 0, false
}

var brandingAssets = map[string]brandingAssetDef{
	"logo": {
		Slug: "logo", Name: "Logo",
		SlotPrefix: "branding.logo.",
		ActiveKey:  settings.BrandingLogoActive, VersionKey: settings.BrandingLogoVersion,
		MaxBytes: 512 << 10, MaxLabel: "512 KiB",
		Accept: "image/png,image/jpeg,image/webp,image/svg+xml",
		Hint:   "PNG, JPEG, WebP, or SVG (sanitized on upload). Up to 512 KiB.",

		DefaultContent: defaultLogoSVG, DefaultStatic: "/static/branding/default-logo.svg",
		AltDefaultContent: defaultFaviconSVG, AltDefaultStatic: "/static/branding/default-favicon.svg",
		AltDefaultLabel: "Default favicon",
	},
	"favicon": {
		Slug: "favicon", Name: "Favicon",
		SlotPrefix: "branding.favicon.",
		ActiveKey:  settings.BrandingFaviconActive, VersionKey: settings.BrandingFaviconVersion,
		MaxBytes: 128 << 10, MaxLabel: "128 KiB",
		Accept: "image/png,image/jpeg,image/webp,image/x-icon,image/svg+xml",
		Hint:   "PNG, JPEG, WebP, ICO, or SVG (sanitized on upload). Up to 128 KiB.",

		DefaultContent: defaultFaviconSVG, DefaultStatic: "/static/branding/default-favicon.svg",
		AltDefaultContent: defaultLogoSVG, AltDefaultStatic: "/static/branding/default-logo.svg",
		AltDefaultLabel: "Default logo",
	},
}

// --- public asset serving ---------------------------------------------------

func (h *Handler) handleBrandingLogo(w http.ResponseWriter, r *http.Request) {
	h.serveBrandingAsset(w, r, brandingAssets["logo"])
}

func (h *Handler) handleBrandingFavicon(w http.ResponseWriter, r *http.Request) {
	h.serveBrandingAsset(w, r, brandingAssets["favicon"])
}

// serveBrandingAsset serves whichever gallery item is active for def. It is
// deliberately unauthenticated: the login page (and every page's <head>)
// renders these before any session exists. Any selection it cannot resolve —
// absent key, unknown value, a slot whose blob has been deleted — degrades to
// the asset's own embedded default rather than a 404 or 500.
func (h *Handler) serveBrandingAsset(w http.ResponseWriter, r *http.Request, def brandingAssetDef) {
	content, mime := def.DefaultContent, "image/svg+xml"
	active := h.settings.String(def.ActiveKey, "default")
	if active == "alt-default" {
		content = def.AltDefaultContent
	} else if n, ok := brandingSlotNum(active); ok {
		blob, err := h.st.Read().SettingBlobGet(r.Context(), def.slotKey(n))
		if err != nil {
			h.log.Error("web: branding asset lookup failed", "key", def.slotKey(n), "err", err)
			http.Error(w, "internal server error", http.StatusInternalServerError)
			return
		}
		if blob != nil {
			content, mime = blob.Content, blob.Mime
		}
	}
	// Strong ETag keyed on the asset's version setting rather than any one
	// blob's timestamp: selection changes must invalidate caches even when no
	// blob was written. Fresh installs have no version key and serve the
	// stable tag "0"; every upload, selection change, and active-slot delete
	// bumps the key.
	etag := brandingETag(h.settings.String(def.VersionKey, "0"))
	h.writeBrandingBytes(w, r, content, mime, etag, "public, max-age=86400")
}

// brandingETag renders a version-setting value as a strong ETag. The value is
// only ever written by this package as a decimal timestamp; anything else
// (a tampered or corrupted row) collapses to "0" so no unvetted bytes are
// ever echoed into a response header.
func brandingETag(v string) string {
	for i := 0; i < len(v); i++ {
		if v[i] < '0' || v[i] > '9' {
			return `"0"`
		}
	}
	if v == "" {
		return `"0"`
	}
	return `"` + v + `"`
}

// writeBrandingBytes writes one branding image response: locked-down CSP,
// caller-chosen cacheability, strong-ETag conditional handling, and the
// stored (upload-time sniffed) MIME type — never anything request-derived.
func (h *Handler) writeBrandingBytes(w http.ResponseWriter, r *http.Request, content []byte, mime, etag, cacheControl string) {
	// Override the app-wide CSP the global middleware already set; see
	// brandingAssetCSP's doc comment for why a stricter, standalone policy
	// applies here. X-Content-Type-Options/Referrer-Policy from ServeHTTP
	// stay as-is; they need no branding-specific override.
	w.Header().Set("Content-Security-Policy", brandingAssetCSP)
	w.Header().Set("Cache-Control", cacheControl)
	w.Header().Set("ETag", etag)
	if inm := r.Header.Get("If-None-Match"); inm != "" && inm == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", mime)
	w.WriteHeader(http.StatusOK)
	w.Write(content)
}

// --- admin slot preview -----------------------------------------------------

// handleAdminBrandingSlotPreview serves one upload slot's image for the
// settings-page gallery. Unlike the active asset this is admin-only: slots
// that are not selected are unpublished admin material and must not be
// enumerable anonymously. Cache-Control private keeps shared caches from
// storing them.
func (h *Handler) handleAdminBrandingSlotPreview(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	def, ok := brandingAssets[r.PathValue("asset")]
	n, nok := brandingSlotNum(r.PathValue("n"))
	if !ok || !nok {
		h.notFound(w, r, "Unknown branding slot.")
		return
	}
	blob, err := h.st.Read().SettingBlobGet(r.Context(), def.slotKey(n))
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	if blob == nil {
		h.notFound(w, r, "Empty branding slot.")
		return
	}
	h.writeBrandingBytes(w, r, blob.Content, blob.Mime,
		fmt.Sprintf(`"%d"`, blob.UpdatedTime), "private, max-age=86400")
}

// --- admin upload / select / delete -----------------------------------------

// brandingRasterMimes are accepted verbatim (sniffed, not trusted from the
// upload's declared Content-Type).
var brandingRasterMimes = map[string]bool{
	"image/png":  true,
	"image/jpeg": true,
	"image/webp": true,
}

// brandingIconMimes are additionally accepted for the favicon slots only.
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

// errBrandingPoolFull signals an upload arriving while every slot is used and
// a default item is selected, so there is nothing to overwrite. The UI grays
// the upload button out in that state; this is the server-side backstop.
var errBrandingPoolFull = errors.New("branding: all slots used and a default is selected")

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

	// Slot placement inside one write transaction: fill the first empty slot,
	// or — with every slot used — overwrite the currently selected one. The
	// active key is read via q (not the cached settings service) so the
	// overwrite decision is consistent with the slot listing. Two truly
	// concurrent uploads may still both pick the same empty slot under
	// read-committed isolation; last-write-wins on one slot is acceptable for
	// an admin-only, human-driven page.
	updated := h.now()
	var slot int
	var replaced bool
	err = h.st.WriteTx(r.Context(), func(q store.Q) error {
		metas, lerr := q.SettingBlobList(r.Context(), def.SlotPrefix)
		if lerr != nil {
			return lerr
		}
		used := make(map[int]bool, len(metas))
		for _, m := range metas {
			if n, ok := brandingSlotNum(strings.TrimPrefix(m.Key, def.SlotPrefix)); ok {
				used[n] = true
			}
		}
		slot, replaced = 0, false
		for i := 1; i <= brandingMaxSlots; i++ {
			if !used[i] {
				slot = i
				break
			}
		}
		if slot == 0 {
			cur, _, gerr := q.SettingGet(r.Context(), def.ActiveKey)
			if gerr != nil {
				return gerr
			}
			n, ok := brandingSlotNum(cur)
			if !ok {
				return errBrandingPoolFull
			}
			slot, replaced = n, true
		}
		return q.SettingBlobSet(r.Context(), &model.SettingBlob{
			Key: def.slotKey(slot), Mime: finalMime, Content: finalContent, UpdatedTime: updated,
		})
	})
	if errors.Is(err, errBrandingPoolFull) {
		h.setFlash(w, fmt.Sprintf("All %d %s slots are in use and a default is selected. Select an upload to replace it, or delete one first.",
			brandingMaxSlots, asset))
		http.Redirect(w, r, "/admin/settings", http.StatusSeeOther)
		return
	}
	if err != nil {
		h.serverError(w, r, err)
		return
	}

	// The upload becomes the active item immediately (preserving the old
	// single-slot "upload → live" behavior), so the version always bumps.
	if err := h.settings.SetString(r.Context(), def.ActiveKey, strconv.Itoa(slot)); err != nil {
		h.serverError(w, r, err)
		return
	}
	if err := h.bumpBrandingVersion(r.Context(), def.VersionKey); err != nil {
		h.serverError(w, r, err)
		return
	}
	h.audit.Record(r.Context(), user, "", audit.BrandingChange, asset,
		fmt.Sprintf("slot=%d mime=%s size=%d", slot, finalMime, len(finalContent)), h.clientIP(r))
	if replaced {
		h.setFlash(w, fmt.Sprintf("%s uploaded, replacing slot %d.", def.Name, slot))
	} else {
		h.setFlash(w, fmt.Sprintf("%s uploaded to slot %d and selected.", def.Name, slot))
	}
	http.Redirect(w, r, "/admin/settings", http.StatusSeeOther)
}

func (h *Handler) handleAdminBrandingSelect(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	asset := r.PathValue("asset")
	def, ok := brandingAssets[asset]
	if !ok {
		h.notFound(w, r, "Unknown branding asset.")
		return
	}
	item := r.PostFormValue("item")
	slotN, isSlot := brandingSlotNum(item)
	if item != "default" && item != "alt-default" && !isSlot {
		h.notFound(w, r, "Unknown branding item.")
		return
	}
	if isSlot {
		blob, err := h.st.Read().SettingBlobGet(r.Context(), def.slotKey(slotN))
		if err != nil {
			h.serverError(w, r, err)
			return
		}
		if blob == nil {
			h.setFlash(w, "That slot is empty.")
			http.Redirect(w, r, "/admin/settings", http.StatusSeeOther)
			return
		}
	}
	if item == h.settings.String(def.ActiveKey, "default") {
		// No-op: keep the version (and therefore public ETags) stable.
		h.setFlash(w, def.Name+" selection unchanged.")
		http.Redirect(w, r, "/admin/settings", http.StatusSeeOther)
		return
	}
	// "default" is stored as key absence so the fresh-install state and the
	// explicitly-selected-default state are indistinguishable.
	var err error
	if item == "default" {
		err = h.settings.Delete(r.Context(), def.ActiveKey)
	} else {
		err = h.settings.SetString(r.Context(), def.ActiveKey, item)
	}
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	if err := h.bumpBrandingVersion(r.Context(), def.VersionKey); err != nil {
		h.serverError(w, r, err)
		return
	}
	h.audit.Record(r.Context(), user, "", audit.BrandingChange, asset, "active="+item, h.clientIP(r))
	h.setFlash(w, def.Name+" selection updated.")
	http.Redirect(w, r, "/admin/settings", http.StatusSeeOther)
}

func (h *Handler) handleAdminBrandingSlotDelete(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	asset := r.PathValue("asset")
	def, ok := brandingAssets[asset]
	if !ok {
		h.notFound(w, r, "Unknown branding asset.")
		return
	}
	// Only numbered slots have a delete route; the two default items are
	// structurally undeletable.
	n, nok := brandingSlotNum(r.PathValue("n"))
	if !nok {
		h.notFound(w, r, "Unknown branding slot.")
		return
	}
	if err := h.st.WriteTx(r.Context(), func(q store.Q) error {
		return q.SettingBlobDelete(r.Context(), def.slotKey(n))
	}); err != nil {
		h.serverError(w, r, err)
		return
	}
	// Deleting the active slot reverts the selection to the asset's own
	// default and bumps the version so public caches drop the dead image.
	// (If we crash between the blob delete and this reset, serveBrandingAsset
	// already treats the dangling selection as the default.) Deleting a
	// non-active slot changes nothing public, so the version stays put.
	if h.settings.String(def.ActiveKey, "default") == strconv.Itoa(n) {
		if err := h.settings.Delete(r.Context(), def.ActiveKey); err != nil {
			h.serverError(w, r, err)
			return
		}
		if err := h.bumpBrandingVersion(r.Context(), def.VersionKey); err != nil {
			h.serverError(w, r, err)
			return
		}
	}
	h.audit.Record(r.Context(), user, "", audit.BrandingChange, asset,
		fmt.Sprintf("deleted slot %d", n), h.clientIP(r))
	h.setFlash(w, fmt.Sprintf("%s upload %d deleted.", def.Name, n))
	http.Redirect(w, r, "/admin/settings", http.StatusSeeOther)
}

// --- settings-page gallery view ---------------------------------------------

// brandingGalleryItem is one selectable image in a settings-page gallery.
type brandingGalleryItem struct {
	ID        string // "default" | "alt-default" | "1".."5"
	URL       string // thumbnail src including cache-buster
	Label     string
	Active    bool
	Deletable bool // numbered upload slots only
}

// brandingGalleryView is the template model for one asset's gallery card.
type brandingGalleryView struct {
	Asset          string // "logo"/"favicon" — form actions and lowercase prose
	Name           string // headings
	Hint           string
	Accept         string
	Items          []brandingGalleryItem
	UsedSlots      int
	MaxSlots       int
	UploadDisabled bool // pool full and a default item active: nothing to overwrite
}

// brandingGalleryView assembles the gallery for one asset from a single
// metadata-only slot listing (no blob content is loaded to render the page).
func (h *Handler) brandingGalleryView(ctx context.Context, slug string) (brandingGalleryView, error) {
	def := brandingAssets[slug]
	metas, err := h.st.Read().SettingBlobList(ctx, def.SlotPrefix)
	if err != nil {
		return brandingGalleryView{}, err
	}

	type slotMeta struct {
		n    int
		mime string
		upd  int64
	}
	var slots []slotMeta
	for _, m := range metas {
		if n, ok := brandingSlotNum(strings.TrimPrefix(m.Key, def.SlotPrefix)); ok {
			slots = append(slots, slotMeta{n: n, mime: m.Mime, upd: m.UpdatedTime})
		}
	}

	active := h.settings.String(def.ActiveKey, "default")
	activeIsSlot := false
	if n, ok := brandingSlotNum(active); ok {
		for _, s := range slots {
			if s.n == n {
				activeIsSlot = true
				break
			}
		}
		if !activeIsSlot {
			// Dangling selection (slot deleted out from under it): render what
			// serveBrandingAsset actually serves — the default.
			active = "default"
		}
	}

	items := []brandingGalleryItem{
		{
			ID: "default", URL: def.DefaultStatic + "?v=" + staticAssetVersion,
			Label: "Default " + slug, Active: active == "default",
		},
		{
			ID: "alt-default", URL: def.AltDefaultStatic + "?v=" + staticAssetVersion,
			Label: def.AltDefaultLabel, Active: active == "alt-default",
		},
	}
	for _, s := range slots {
		id := strconv.Itoa(s.n)
		items = append(items, brandingGalleryItem{
			ID:        id,
			URL:       fmt.Sprintf("/admin/branding/%s/slot/%d?v=%d", slug, s.n, s.upd),
			Label:     fmt.Sprintf("Upload %d (%s)", s.n, s.mime),
			Active:    active == id,
			Deletable: true,
		})
	}

	return brandingGalleryView{
		Asset:          slug,
		Name:           def.Name,
		Hint:           def.Hint,
		Accept:         def.Accept,
		Items:          items,
		UsedSlots:      len(slots),
		MaxSlots:       brandingMaxSlots,
		UploadDisabled: len(slots) == brandingMaxSlots && !activeIsSlot,
	}, nil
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
