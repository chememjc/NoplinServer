package web

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"golang.org/x/crypto/bcrypt"

	"curtisanalytical.com/noplin/internal/audit"
	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/ratelimit"
	"curtisanalytical.com/noplin/internal/service"
	"curtisanalytical.com/noplin/internal/settings"
	"curtisanalytical.com/noplin/internal/store"
	"curtisanalytical.com/noplin/internal/twofa"
)

// sessionRow is one active session shown on /account.
type sessionRow struct {
	ID        string
	Kind      string // "Web" or "Sync API"
	Created   string
	IsCurrent bool
}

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
	// Server backup status, shown read-only so users can see their content
	// is being backed up. Times only — status detail and paths are admin-only.
	BackupsAvailable bool
	BackupEnabled    bool
	LastBackup       string
	NextBackup       string
	Sessions         []sessionRow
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
	// Read-only backup visibility. Only Available/Enabled/LastRun/NextRun may
	// reach this page: LastStatus and directory paths stay admin-only.
	bk := h.backupScheduleInfo()
	data.BackupsAvailable = bk.Available
	data.BackupEnabled = bk.Enabled
	data.LastBackup = bk.LastRun
	data.NextBackup = bk.NextRun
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
	if sessions, err := h.auth.ListSessions(r.Context(), user.ID); err == nil {
		for i := range sessions {
			s := &sessions[i]
			kind := "Sync API"
			if s.Kind == model.SessionWeb {
				kind = "Web"
			}
			data.Sessions = append(data.Sessions, sessionRow{
				ID:        s.ID,
				Kind:      kind,
				Created:   formatTimeMS(s.CreatedTime),
				IsCurrent: sess != nil && s.ID == sess.ID,
			})
		}
	}
	h.render(w, r, http.StatusOK, "account.html", "Account", user, sess, data)
}

// handleAccountSessionRevoke closes one of the user's sessions (web or API).
func (h *Handler) handleAccountSessionRevoke(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	id := r.PathValue("id")
	ok, err := h.auth.RevokeSession(r.Context(), user.ID, id)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	if ok {
		h.audit.Record(r.Context(), user, user.Email, audit.SessionRevoke, id, "", h.clientIP(r))
		if sess != nil && id == sess.ID {
			// Revoked the session serving this request.
			http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", MaxAge: -1, HttpOnly: true})
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		h.setFlash(w, "Session closed.")
	}
	http.Redirect(w, r, "/account", http.StatusSeeOther)
}

// accountPasswordData drives the /account/password page.
type accountPasswordData struct {
	// Forced marks a must-change (temporary) password: the authed middleware
	// confines the user here until they set a new one.
	Forced bool
}

func (h *Handler) handleAccountPasswordForm(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	h.render(w, r, http.StatusOK, "account_password.html", "Change password", user, sess,
		accountPasswordData{Forced: user.MustChangePassword})
}

// handleAccountPassword is the self-service password change. It re-verifies
// the current password, and on success clears any must-change flag, revokes
// every other session (a changed credential must evict outstanding logins,
// matching the admin and emailed-token reset paths) and re-issues this one.
func (h *Handler) handleAccountPassword(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	back := func(msg string) {
		h.setFlash(w, msg)
		http.Redirect(w, r, "/account/password", http.StatusSeeOther)
	}
	// Failed current-password attempts draw on the same per-account budget as
	// login: a stolen session must not be a free brute-force oracle for the
	// one credential its thief is missing.
	acctKey := ratelimit.LoginAccountKey(user.Email)
	if !h.limiter.Allowed(acctKey) {
		back("Too many attempts. Please try again later.")
		return
	}
	if _, err := h.auth.VerifyPassword(r.Context(), user.Email, r.PostFormValue("current")); err != nil {
		if errors.Is(err, service.ErrBadCredentials) {
			h.limiter.Record(acctKey)
			back("Current password is incorrect.")
			return
		}
		h.serverError(w, r, err)
		return
	}
	h.limiter.Reset(acctKey)
	password := r.PostFormValue("password")
	if err := h.passwordPolicyError(password); err != nil {
		back(err.Error())
		return
	}
	if password != r.PostFormValue("confirm") {
		back("The new passwords do not match.")
		return
	}
	// Reject reuse of the current password. This is what makes the forced
	// change meaningful: otherwise a user could "reset" an admin-issued
	// temporary password to itself, clearing must_change_password while
	// leaving the emailed credential fully live for sync.
	if bcrypt.CompareHashAndPassword([]byte(user.PasswordHash), []byte(password)) == nil {
		back("Choose a password different from your current one.")
		return
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcryptCost)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	err = h.st.WriteTx(r.Context(), func(q store.Q) error {
		u, err := q.UserByID(r.Context(), user.ID)
		if err != nil || u == nil {
			return err
		}
		u.PasswordHash = string(hash)
		u.MustChangePassword = false
		u.UpdatedTime = h.now()
		if err := q.UpdateUser(r.Context(), u); err != nil {
			return err
		}
		return q.DeleteSessionsByUser(r.Context(), u.ID)
	})
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	// Keep the in-memory user in step so the redirect below isn't bounced by
	// the must-change gate, and re-issue the session the revocation killed.
	user.MustChangePassword = false
	if err := h.reissueSession(w, r, user); err != nil {
		h.serverError(w, r, err)
		return
	}
	h.audit.Record(r.Context(), user, user.Email, audit.UserPasswordChange, "", "", h.clientIP(r))
	h.setFlash(w, "Password changed.")
	http.Redirect(w, r, "/notebooks", http.StatusSeeOther)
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
