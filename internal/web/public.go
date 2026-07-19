package web

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"html/template"
	"net/http"
	"strings"

	"golang.org/x/crypto/bcrypt"

	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/serial"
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
	Title     string
	Body      template.HTML
	ShareID   string
	Locked    bool // password required, not yet unlocked
	BadPass   bool // last unlock attempt was wrong
	Expired   bool
	Encrypted bool
	NotFound  bool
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
	share, err := h.shares.PublicNoteShare(r.Context(), id)
	if err != nil {
		h.publicServerError(w, err)
		return
	}
	if share == nil {
		h.renderPublic(w, http.StatusNotFound, publicShareData{NotFound: true})
		return
	}
	if share.ExpiresTime > 0 && h.now() > share.ExpiresTime {
		h.renderPublic(w, http.StatusOK, publicShareData{Expired: true})
		return
	}
	if share.PasswordHash != "" && !h.isUnlocked(r, share) {
		h.renderPublic(w, http.StatusOK, publicShareData{Locked: true, ShareID: share.ID})
		return
	}

	it, err := h.st.Read().ItemByJopID(r.Context(), share.OwnerID, share.NoteID)
	if err != nil {
		h.publicServerError(w, err)
		return
	}
	if it == nil || it.JopType != model.JopNote {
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
		Title: doc.Title,
		Body:  h.renderMarkdownWithResources(doc.Body, resolve),
	})
}

// handlePublicUnlock verifies the share password and, on success, sets the
// short-lived unlock cookie. This route is public but same-origin-checked.
func (h *Handler) handlePublicUnlock(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := r.ParseForm(); err != nil || !h.sameOrigin(r) {
		h.renderPublic(w, http.StatusForbidden, publicShareData{NotFound: true})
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
	// The resource id is only shape-checked (32 hex); confirm it is actually
	// referenced by the published note before streaming it. Otherwise a valid
	// share id could be used to read ANY of the owner's resources by guessing or
	// enumerating ids. A resource is referenced when its Joplin link form
	// (`:/<resID>`) appears in the note body.
	note, err := h.st.Read().ItemByJopID(r.Context(), share.OwnerID, share.NoteID)
	if err != nil {
		h.publicServerError(w, err)
		return
	}
	if note == nil || !noteReferencesResource(note, resID) {
		http.NotFound(w, r)
		return
	}
	blob, err := h.st.Read().ItemContentByOwnerName(r.Context(), share.OwnerID, ".resource/"+resID)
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
	if meta, err := h.st.Read().ItemByJopID(r.Context(), share.OwnerID, resID); err == nil && meta != nil {
		if doc, err := serial.ParseDoc(meta.Content); err == nil {
			if m, ok := doc.GetProp("mime"); ok {
				mime = m
			}
		}
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", publicCSP)
	if isImageMime(mime) {
		w.Header().Set("Content-Type", mime)
		w.Header().Set("Content-Disposition", "inline")
	} else {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", "attachment")
	}
	w.WriteHeader(http.StatusOK)
	w.Write(blob)
}

func isImageMime(m string) bool {
	return len(m) >= 6 && m[:6] == "image/"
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

// renderPublic writes the standalone public page with its tight CSP. It never
// consults or exposes the session.
func (h *Handler) renderPublic(w http.ResponseWriter, status int, data publicShareData) {
	t, ok := h.templates["public_share.html"]
	if !ok {
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	var buf bytes.Buffer
	if err := t.ExecuteTemplate(&buf, "public_share.html", data); err != nil {
		h.log.Error("web: public template render failed", "err", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Security-Policy", publicCSP)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	buf.WriteTo(w)
}

func (h *Handler) publicServerError(w http.ResponseWriter, err error) {
	if err != nil {
		h.log.Error("web: public server error", "err", err)
	}
	h.renderPublic(w, http.StatusInternalServerError, publicShareData{NotFound: true})
}
