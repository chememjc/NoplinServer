package web

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"html/template"
	"net/http"
	"regexp"
	"strings"

	"golang.org/x/crypto/bcrypt"

	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/ratelimit"
	"curtisanalytical.com/noplin/internal/serial"
	"curtisanalytical.com/noplin/internal/settings"
)

// publicCSP is a deliberately tight policy for the public publish page: no
// scripts at all, no framing, images only from same-origin or data:, inline
// styles only (the template inlines its CSS so the page has no /static
// dependency and cannot reach the authenticated UI).
const publicCSP = "default-src 'none'; img-src 'self' data:; style-src 'unsafe-inline'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'"

// unlockMaxAge bounds the lifetime of a password-unlock cookie (seconds).
const unlockMaxAge = 3600

// publicShareData drives templates/public_share.html. Exactly one of the
// state flags (NotFound/Expired/Locked/Encrypted) or a Body is meaningful.
type publicShareData struct {
	Title string
	Body  template.HTML
	// ChromaCSS is the generated syntax-highlighting stylesheet, inlined because
	// this page's CSP permits no external stylesheet (style-src 'unsafe-inline'
	// only). It is a template.CSS so html/template emits it into <style>
	// verbatim; the content is generated from a fixed chroma style, never from
	// user input.
	ChromaCSS template.CSS
	// AppName, FaviconVersion and LogoVersion drive the footer credit, the
	// favicon link and the header logo; populated centrally in renderPublic
	// like ChromaCSS is. The public page's CSP (img-src 'self' data:) already
	// permits the favicon and logo fetches, so no CSP change is needed here.
	AppName        string
	FaviconVersion string
	LogoVersion    string
	// NoteWidthPx caps the page column. The public page has no user context,
	// so this is always the admin system default (notes.max_width_default),
	// never a per-user override; populated centrally in renderPublic.
	NoteWidthPx int64
	ShareID     string
	Locked      bool // password required, not yet unlocked
	BadPass     bool // last unlock attempt was wrong
	Expired     bool
	Encrypted   bool
	NotFound    bool
	// Anonymous editing (allow_anonymous_edit shares). CanEdit shows the Edit
	// link on the view state; EditMode renders the textarea form with the raw
	// EditBody and the CAS token BaseUpdatedTime; Conflict flags a save that
	// lost a race with a newer write (the visitor's text is preserved in
	// EditBody); EditError carries a save-refusal notice (e.g. too large).
	CanEdit         bool
	EditMode        bool
	EditBody        string
	BaseUpdatedTime int64
	Conflict        bool
	EditError       string
}

// unlockToken is the HMAC binding a share id to its current password hash. It
// changes if the owner re-publishes with a different password, invalidating
// stale cookies.
func (h *Handler) unlockToken(share *model.Share) string {
	mac := hmac.New(sha256.New, h.unlockKey)
	mac.Write([]byte(share.ID))
	mac.Write([]byte{0})
	mac.Write([]byte(share.PasswordHash))
	return hex.EncodeToString(mac.Sum(nil))
}

func (h *Handler) unlockCookieName(shareID string) string {
	return "noplin_unlock_" + shareID
}

// isUnlocked reports whether the request carries a valid unlock cookie for a
// password-protected share.
func (h *Handler) isUnlocked(r *http.Request, share *model.Share) bool {
	c, err := r.Cookie(h.unlockCookieName(share.ID))
	if err != nil {
		return false
	}
	want := h.unlockToken(share)
	return subtle.ConstantTimeCompare([]byte(c.Value), []byte(want)) == 1
}

// handlePublicShare renders a published note (type-1 share) with no auth. The
// share row is the sole authorization; folder shares and unknown ids are 404.
func (h *Handler) handlePublicShare(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	// The admin kill switch has to darken links that already exist, otherwise
	// turning publishing off during an incident stops nothing that matters.
	if !h.featureEnabled("publishing") {
		h.renderPublic(w, http.StatusNotFound, publicShareData{NotFound: true})
		return
	}
	ip := h.clientIP(r)
	if h.pubShareLimiter != nil && !h.pubShareLimiter.Allow(ratelimit.PublicShareIPKey(ip), ratelimit.PublicShareIDKey(id)) {
		h.rateLimitRefuse(r, "public_share", "GET /shares/{id}")
		w.Header().Set("Retry-After", "300")
		http.Error(w, "Too many requests. Please try again later.", http.StatusTooManyRequests)
		return
	}
	share, err := h.shares.PublicNoteShare(r.Context(), id)
	if err != nil {
		h.publicServerError(w, err)
		return
	}
	if share == nil {
		// PublicNoteShare treats expiry as not-found (API parity). The web
		// page still offers a dedicated expired message when the row exists.
		if exp, eerr := h.shares.IsExpiredPublicNote(r.Context(), id); eerr == nil && exp {
			h.renderPublic(w, http.StatusOK, publicShareData{Expired: true})
			return
		}
		h.renderPublic(w, http.StatusNotFound, publicShareData{NotFound: true})
		return
	}
	if share.PasswordHash != "" && !h.isUnlocked(r, share) {
		h.renderPublic(w, http.StatusOK, publicShareData{Locked: true, ShareID: share.ID})
		return
	}

	it, err := h.shares.ServableNote(r.Context(), share)
	if err != nil {
		h.publicServerError(w, err)
		return
	}
	if it == nil {
		h.renderPublic(w, http.StatusNotFound, publicShareData{NotFound: true})
		return
	}
	if it.JopEncryptionApplied {
		h.renderPublic(w, http.StatusOK, publicShareData{Encrypted: true})
		return
	}
	doc, err := serial.ParseDoc(it.Content)
	if err != nil {
		h.publicServerError(w, err)
		return
	}
	// Rewrite Joplin :/<resourceId> links to the public streaming sub-route.
	resolve := func(resID string) string {
		return "/shares/" + share.ID + "/resource/" + resID
	}
	h.renderPublic(w, http.StatusOK, publicShareData{
		Title:   doc.Title,
		Body:    h.renderMarkdownWithResources(doc.Body, resolve),
		ShareID: share.ID,
		CanEdit: share.AllowAnonymousEdit,
	})
}

// handlePublicUnlock verifies the share password and, on success, sets the
// short-lived unlock cookie. This route is public but same-origin-checked.
func (h *Handler) handlePublicUnlock(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !h.featureEnabled("publishing") {
		h.renderPublic(w, http.StatusNotFound, publicShareData{NotFound: true})
		return
	}
	if err := r.ParseForm(); err != nil || !h.sameOrigin(r) {
		h.renderPublic(w, http.StatusForbidden, publicShareData{NotFound: true})
		return
	}
	// This route is anonymous and each attempt costs a bcrypt cost-12
	// comparison (~250ms of CPU), which makes it both an unlimited online
	// brute force against a user-chosen publish password and a cheap
	// CPU-exhaustion primitive. Throttle before doing any hashing: per IP,
	// and per share so one link cannot be ground down from many addresses.
	// sameOrigin above is not a control here — a non-browser client sets
	// Origin freely.
	if !h.limiter.Allow(ratelimit.UnlockIPKey(h.clientIP(r)), ratelimit.UnlockShareKey(id)) {
		w.Header().Set("Retry-After", "300")
		h.renderPublic(w, http.StatusTooManyRequests, publicShareData{Locked: true, BadPass: true, ShareID: id})
		return
	}
	share, err := h.shares.PublicNoteShare(r.Context(), id)
	if err != nil {
		h.publicServerError(w, err)
		return
	}
	if share == nil || share.PasswordHash == "" {
		h.renderPublic(w, http.StatusNotFound, publicShareData{NotFound: true})
		return
	}
	if share.ExpiresTime > 0 && h.now() > share.ExpiresTime {
		h.renderPublic(w, http.StatusOK, publicShareData{Expired: true})
		return
	}
	pass := r.PostFormValue("password")
	if bcrypt.CompareHashAndPassword([]byte(share.PasswordHash), []byte(pass)) != nil {
		h.renderPublic(w, http.StatusUnauthorized, publicShareData{Locked: true, BadPass: true, ShareID: share.ID})
		return
	}
	// Correct password: clear the per-share budget so a popular link shared
	// with many people does not throttle itself.
	h.limiter.Reset(ratelimit.UnlockShareKey(share.ID))
	http.SetCookie(w, &http.Cookie{
		Name:     h.unlockCookieName(share.ID),
		Value:    h.unlockToken(share),
		Path:     "/shares/" + share.ID,
		MaxAge:   unlockMaxAge,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   h.cfg.Web.SecureCookies,
	})
	http.Redirect(w, r, "/shares/"+share.ID, http.StatusSeeOther)
}

// handlePublicResource streams a resource blob belonging to the published
// note's owner. Access is gated by the same expiry/password rules as the page.
func (h *Handler) handlePublicResource(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	resID := r.PathValue("resourceID")
	if !h.featureEnabled("publishing") {
		http.NotFound(w, r)
		return
	}
	if !resourceIDRe.MatchString(resID) || len(resID) != 32 {
		http.NotFound(w, r)
		return
	}
	share, err := h.shares.PublicNoteShare(r.Context(), id)
	if err != nil {
		h.publicServerError(w, err)
		return
	}
	if share == nil {
		http.NotFound(w, r)
		return
	}
	if share.ExpiresTime > 0 && h.now() > share.ExpiresTime {
		http.Error(w, "gone", http.StatusGone)
		return
	}
	if share.PasswordHash != "" && !h.isUnlocked(r, share) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	// Resolve the served note the same way the page does — by the share's
	// immutable ItemID, re-validating a recipient publisher's permission —
	// so the resource route cannot be steered onto a different owner's note
	// (see Shares.ServableNote).
	note, err := h.shares.ServableNote(r.Context(), share)
	if err != nil {
		h.publicServerError(w, err)
		return
	}
	// The resource id is only shape-checked (32 hex); confirm it is actually
	// referenced by the served note before streaming it. Otherwise a valid
	// share id could be used to read ANY of the owner's resources by guessing
	// or enumerating ids. A resource is referenced when its Joplin link form
	// (`:/<resID>`) appears in the note body; anonymous and note-share edits
	// are constrained (see the reference-subset check on the save paths) so a
	// non-owner cannot inject a reference to exfiltrate an unrelated resource.
	if note == nil || !noteReferencesResource(note, resID) {
		http.NotFound(w, r)
		return
	}
	// Resolve the resource under the NOTE OWNER's namespace (note.UserID) —
	// the note is authoritative now, and its resources belong to its owner
	// (for a recipient publish that is the sharer, not the publisher).
	meta, err := h.st.Read().ItemByJopID(r.Context(), note.UserID, resID)
	if err != nil {
		h.publicServerError(w, err)
		return
	}
	if meta == nil {
		http.NotFound(w, r)
		return
	}
	// The blob is stored under the resource OWNER's namespace (meta.UserID),
	// which for shared-notebook resources is the uploader, not necessarily
	// the note owner.
	blob, err := h.st.Read().ItemContentByOwnerName(r.Context(), meta.UserID, ".resource/"+resID)
	if err != nil {
		h.publicServerError(w, err)
		return
	}
	if blob == nil {
		http.NotFound(w, r)
		return
	}
	// Best-effort mime from the resource metadata item. Only image types are
	// served with their real Content-Type and inline; everything else is an
	// opaque octet-stream attachment (with nosniff, so no MIME confusion).
	mime := ""
	if doc, err := serial.ParseDoc(meta.Content); err == nil {
		if m, ok := doc.GetProp("mime"); ok {
			mime = m
		}
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", publicCSP)
	// A password-protected link's content must not be retained by a shared
	// proxy or a CDN placed in front of the reverse proxy and then handed to
	// clients that never presented the unlock cookie.
	h.setPublicCacheHeaders(w, share)
	if isInlineImageMime(mime) {
		w.Header().Set("Content-Type", mime)
		w.Header().Set("Content-Disposition", "inline")
	} else {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", "attachment")
	}
	w.WriteHeader(http.StatusOK)
	w.Write(blob)
}

// isInlineImageMime reports whether a resource may be served with its declared
// Content-Type and Content-Disposition: inline.
//
// The mime string comes from the uploader's own resource metadata item, so it
// is fully attacker-controlled. A prefix test on "image/" therefore admits
// image/svg+xml — and an SVG served inline from this origin is an active
// document, not a picture: it can carry <script>, and a victim who follows the
// resource URL executes it with their session cookie attached. The markdown
// renderer already excludes SVG from data: image URLs for exactly this reason
// (see dataImageSubtypes); this is the same allowlist, applied to the same
// threat, so the two paths cannot disagree.
//
// Today the public page's CSP has no script-src at all and would block the
// script anyway. That is one header away from being the only thing standing
// between a user upload and stored XSS, which is not where a control belongs.
func isInlineImageMime(m string) bool {
	// Strip any parameters ("image/png; charset=..."), then compare exactly.
	if i := strings.IndexByte(m, ';'); i >= 0 {
		m = m[:i]
	}
	m = strings.ToLower(strings.TrimSpace(m))
	sub, ok := strings.CutPrefix(m, "image/")
	if !ok {
		return false
	}
	for _, allowed := range inlineImageSubtypes {
		if sub == allowed {
			return true
		}
	}
	return false
}

// inlineImageSubtypes are the image subtypes served with their real
// Content-Type and Content-Disposition: inline.
//
// This is deliberately a separate list from markdown.go's dataImageSubtypes,
// which governs a different threat (what may appear in a data: URI inside note
// markup) and is intentionally minimal. Here the concern is only "can a
// browser treat this as an active document", so every inert raster format
// belongs — restricting it to the data:-URI four would break BMP/TIFF/AVIF/
// HEIC attachments and the non-canonical but common "image/jpg".
//
// The exclusions are what matter: svg+xml (scriptable), and anything
// non-raster, which fall through to octet-stream + attachment.
var inlineImageSubtypes = []string{
	"png", "jpeg", "jpg", "gif", "webp",
	"bmp", "tiff", "avif", "heic", "heif", "x-icon", "vnd.microsoft.icon",
}

// noteReferencesResource reports whether the published note links to resID via
// the Joplin `:/<resourceId>` resource-link form. It is the authorization check
// for the public resource sub-route: only resources the note actually embeds may
// be streamed.
func noteReferencesResource(note *model.Item, resID string) bool {
	doc, err := serial.ParseDoc(note.Content)
	if err != nil {
		return false
	}
	return strings.Contains(doc.Body, ":/"+resID)
}

// resourceRefRe matches Joplin `:/<32hex>` resource links in a note body.
var resourceRefRe = regexp.MustCompile(`:/([0-9a-f]{32})`)

// bodyResourceRefs is the set of resource ids a note body links to.
func bodyResourceRefs(body string) map[string]bool {
	out := map[string]bool{}
	for _, m := range resourceRefRe.FindAllStringSubmatch(body, -1) {
		out[m[1]] = true
	}
	return out
}

// addsResourceRef reports whether newBody references a resource oldBody did
// not. It is the guard that keeps the resource sub-route's "referenced by the
// note" check an authorization boundary even when the party doing the edit is
// not the note's owner (an anonymous public editor, or a write-capable
// note-user-share recipient): they may rewrite prose freely, but may not
// introduce a `:/id` reference to pull an unrelated resource out of the
// owner's account.
func addsResourceRef(newBody, oldBody string) bool {
	old := bodyResourceRefs(oldBody)
	for id := range bodyResourceRefs(newBody) {
		if !old[id] {
			return true
		}
	}
	return false
}

// renderPublic writes the standalone public page with its tight CSP. It never
// consults or exposes the session.
func (h *Handler) renderPublic(w http.ResponseWriter, status int, data publicShareData) {
	t, ok := h.templates["public_share.html"]
	if !ok {
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	data.ChromaCSS = chromaCSS
	data.AppName = h.appName()
	data.FaviconVersion = h.settings.String(settings.BrandingFaviconVersion, "0")
	data.LogoVersion = h.settings.String(settings.BrandingLogoVersion, "0")
	// System default only: there is no user here to carry an override.
	data.NoteWidthPx = h.effectiveNoteWidth(nil)
	var buf bytes.Buffer
	if err := t.ExecuteTemplate(&buf, "public_share.html", data); err != nil {
		h.log.Error("web: public template render failed", "err", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Security-Policy", publicCSP)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	// What this page renders depends on the unlock cookie, and for a
	// password-protected link the body is the secret itself. renderPublic does
	// not know which share it is serving, so it takes the conservative branch
	// unconditionally; the pages are small and uncached delivery costs little.
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Vary", "Cookie")
	w.WriteHeader(status)
	buf.WriteTo(w)
}

// setPublicCacheHeaders keeps password-protected content out of shared caches.
// Without this a proxy or CDN in front of the reverse proxy may heuristically
// cache a 200 that carries no freshness information and later hand it to a
// client that never presented the unlock cookie.
func (h *Handler) setPublicCacheHeaders(w http.ResponseWriter, share *model.Share) {
	w.Header().Set("Vary", "Cookie")
	if share != nil && share.PasswordHash == "" {
		// Deliberately public: a short shared-cache lifetime is fine and helps
		// a widely circulated link.
		w.Header().Set("Cache-Control", "public, max-age=300")
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
}

func (h *Handler) publicServerError(w http.ResponseWriter, err error) {
	if err != nil {
		h.log.Error("web: public server error", "err", err)
	}
	h.renderPublic(w, http.StatusInternalServerError, publicShareData{NotFound: true})
}
