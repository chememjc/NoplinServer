package web

import (
	"net/http"
	"strconv"
	"strings"

	"curtisanalytical.com/noplin/internal/audit"
	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/settings"
	"curtisanalytical.com/noplin/internal/store"
	"curtisanalytical.com/noplin/internal/twofa"
)

// accountData drives the /account page.
type accountData struct {
	TwoFAAvailable bool
	Enabled        bool              // 2FA confirmed and active
	Required       bool              // admin requires 2FA for this user
	PendingSetup   bool              // a secret exists but is not yet confirmed
	Enrollment     *twofa.Enrollment // shown while PendingSetup
	// Note width preference. NoteWidthSection gates the whole card: when the
	// admin disallows overrides the section is hidden entirely, not disabled.
	NoteWidthSection bool
	NoteWidthSet     bool  // user has a stored override
	NoteWidthPx      int64 // value for the input: user override, else system default
	SystemNoteWidth  int64
}

func (h *Handler) handleAccount(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	sysWidth := h.effectiveNoteWidth(nil)
	data := accountData{
		TwoFAAvailable:   h.featureEnabled("twofa"),
		Enabled:          user.TOTPEnabled,
		Required:         user.TOTPRequired,
		NoteWidthSection: h.settings.Bool(settings.NotesMaxWidthOverride, true),
		NoteWidthSet:     user.MaxNoteWidth > 0,
		NoteWidthPx:      sysWidth,
		SystemNoteWidth:  sysWidth,
	}
	if user.MaxNoteWidth > 0 {
		data.NoteWidthPx = clampNoteWidth(user.MaxNoteWidth)
	}
	// A stored-but-unconfirmed secret means enrollment is mid-flight: rebuild
	// the QR so the user can finish. An enabled account never shows the QR.
	if data.TwoFAAvailable && !user.TOTPEnabled && user.TOTPSecret != "" {
		enr, err := h.twofa.PendingEnrollment(r.Context(), user)
		if err != nil {
			h.serverError(w, r, err)
			return
		}
		data.PendingSetup = true
		data.Enrollment = enr
	}
	h.render(w, r, http.StatusOK, "account.html", "Account", user, sess, data)
}

// handleAccount2FASetup starts (or restarts) enrollment: generate a secret,
// store it pending, and return to /account which renders the QR.
func (h *Handler) handleAccount2FASetup(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	if !h.featureEnabled("twofa") {
		h.notFound(w, r, "Two-factor authentication is not available.")
		return
	}
	if user.TOTPEnabled {
		h.setFlash(w, "Two-factor authentication is already enabled.")
		http.Redirect(w, r, "/account", http.StatusSeeOther)
		return
	}
	if _, err := h.twofa.Setup(r.Context(), user); err != nil {
		h.serverError(w, r, err)
		return
	}
	http.Redirect(w, r, "/account", http.StatusSeeOther)
}

// handleAccount2FAEnable confirms enrollment with a code and reveals the
// one-time recovery codes.
func (h *Handler) handleAccount2FAEnable(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	if !h.featureEnabled("twofa") {
		h.notFound(w, r, "Two-factor authentication is not available.")
		return
	}
	if user.TOTPSecret == "" {
		h.setFlash(w, "Start setup first.")
		http.Redirect(w, r, "/account", http.StatusSeeOther)
		return
	}
	codes, err := h.twofa.Enable(r.Context(), user, r.PostFormValue("code"))
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	if codes == nil {
		h.setFlash(w, "That code was not valid. Scan the QR again and enter a fresh code.")
		http.Redirect(w, r, "/account", http.StatusSeeOther)
		return
	}
	// Show the recovery codes exactly once. Reload the user so nav reflects the
	// now-enabled state.
	user.TOTPEnabled = true
	h.audit.Record(r.Context(), user, user.Email, audit.TwoFAEnroll, "", "", h.clientIP(r))
	h.render(w, r, http.StatusOK, "twofa_codes.html", "Recovery codes", user, sess, codes)
}

// handleAccount2FADisable turns off 2FA after re-verifying a current code or
// the account password.
func (h *Handler) handleAccount2FADisable(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	if !user.TOTPEnabled {
		http.Redirect(w, r, "/account", http.StatusSeeOther)
		return
	}
	if user.TOTPRequired {
		h.setFlash(w, "An administrator requires two-factor authentication on your account; it cannot be disabled.")
		http.Redirect(w, r, "/account", http.StatusSeeOther)
		return
	}
	code := r.PostFormValue("code")
	password := r.PostFormValue("password")
	ok := false
	if code != "" {
		v, err := h.twofa.VerifyLogin(r.Context(), user, code)
		if err != nil {
			h.serverError(w, r, err)
			return
		}
		ok = v
	}
	if !ok && password != "" {
		if _, err := h.auth.VerifyPassword(r.Context(), user.Email, password); err == nil {
			ok = true
		}
	}
	if !ok {
		h.setFlash(w, "Provide a valid current code or your password to disable two-factor authentication.")
		http.Redirect(w, r, "/account", http.StatusSeeOther)
		return
	}
	if err := h.twofa.Disable(r.Context(), user.ID); err != nil {
		h.serverError(w, r, err)
		return
	}
	// Disable revokes every session for the account, which is right — dropping
	// a factor must not leave an attacker's session alive — but it also kills
	// the one this request is using. Issue a fresh session so the user who just
	// performed a deliberate action is not silently bounced to the login page.
	// The rotation is a bonus: the old session id is no longer valid anywhere.
	if err := h.reissueSession(w, r, user); err != nil {
		h.serverError(w, r, err)
		return
	}
	h.audit.Record(r.Context(), user, user.Email, audit.TwoFADisable, "", "", h.clientIP(r))
	h.setFlash(w, "Two-factor authentication disabled.")
	http.Redirect(w, r, "/account", http.StatusSeeOther)
}

// handleAccountNoteWidth stores (or clears) the user's note width override.
// When the admin disallows overrides the route goes dark: 404, matching the
// hidden account-page section.
func (h *Handler) handleAccountNoteWidth(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	if !h.settings.Bool(settings.NotesMaxWidthOverride, true) {
		h.notFound(w, r, "Not found.")
		return
	}
	var width int64 // unchecked box → 0 → no override
	if r.PostFormValue("override") != "" {
		n, err := strconv.ParseInt(strings.TrimSpace(r.PostFormValue("width")), 10, 64)
		if err != nil || n <= 0 {
			h.setFlash(w, "Note width must be a number of pixels between 600 and 3840.")
			http.Redirect(w, r, "/account", http.StatusSeeOther)
			return
		}
		width = clampNoteWidth(n)
	}
	err := h.st.WriteTx(r.Context(), func(q store.Q) error {
		target, err := q.UserByID(r.Context(), user.ID)
		if err != nil {
			return err
		}
		if target == nil {
			return nil
		}
		target.MaxNoteWidth = width
		target.UpdatedTime = h.now()
		return q.UpdateUser(r.Context(), target)
	})
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	if width > 0 {
		h.setFlash(w, "Note width set to "+strconv.FormatInt(width, 10)+" px.")
	} else {
		h.setFlash(w, "Note width follows the system default.")
	}
	http.Redirect(w, r, "/account", http.StatusSeeOther)
}
