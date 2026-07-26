package web

import (
	"errors"
	"net/http"

	"curtisanalytical.com/noplin/internal/audit"
	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/ratelimit"
	"curtisanalytical.com/noplin/internal/service"
)

func (h *Handler) handleLoginForm(w http.ResponseWriter, r *http.Request) {
	// Already logged in? Go to the app.
	if user, _, _ := h.session(r); user != nil {
		http.Redirect(w, r, "/notebooks", http.StatusSeeOther)
		return
	}
	h.render(w, r, http.StatusOK, "login.html", "Sign in", nil, nil, nil)
}

func (h *Handler) handleLogin(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		h.forbidden(w, r, "Malformed form submission.")
		return
	}
	// The login POST has no session yet, so only the origin/referer host is
	// verified (no CSRF token to compare against).
	if !h.sameOrigin(r) {
		h.forbidden(w, r, "Request origin rejected.")
		return
	}
	// Per-IP first: it is the bucket that protects the CPU, so it is checked
	// before any bcrypt work happens.
	if !h.limiter.Allow(ratelimit.LoginIPKey(h.clientIP(r))) {
		h.renderLoginError(w, r, "Too many attempts. Please wait a few minutes and try again.")
		return
	}

	email := r.PostFormValue("email")
	password := r.PostFormValue("password")

	// Per-account throttling applies to the FAILURE path only.
	//
	// Keying on the IP alone leaves password spraying from a botnet
	// unthrottled. But gating the whole handler on a per-account counter hands
	// anyone who knows an email address a lockout button: 20 wrong guesses and
	// the real owner is refused for the rest of the window even with the
	// correct password. So the password is verified first, and the account
	// bucket only decides how a *failed* attempt is answered. A user who knows
	// their own password is therefore never locked out, while a spraying
	// attacker still pays a bcrypt and an IP-bucket slot per guess.
	acctKey := ratelimit.LoginAccountKey(email)
	user, err := h.auth.VerifyPassword(r.Context(), email, password)
	if err != nil {
		if errors.Is(err, service.ErrBadCredentials) {
			h.limiter.Record(acctKey)
			h.audit.Record(r.Context(), nil, email, audit.LoginFailure, "web", "bad credentials", h.clientIP(r))
			if !h.limiter.Allowed(acctKey) {
				h.renderLoginError(w, r, "Too many failed attempts for this account. Please wait a few minutes and try again.")
				return
			}
			h.renderLoginError(w, r, "Invalid email or password.")
			return
		}
		h.serverError(w, r, err)
		return
	}
	h.limiter.Reset(acctKey)

	// 2FA gate: if the user has TOTP enabled, defer the session and run a
	// second-factor challenge. The password check is remembered only via the
	// short-lived signed pending cookie. This is deliberately NOT gated on the
	// feature.twofa flag: turning the feature off governs enrollment (the
	// /account enable UI and the forced-enrollment redirect), but must never
	// downgrade a user who has already enabled TOTP to password-only login.
	if user.TOTPEnabled {
		h.setPending2FA(w, user.ID)
		http.Redirect(w, r, "/login/2fa", http.StatusSeeOther)
		return
	}

	h.completeWebLogin(w, r, user)
}

// completeWebLogin issues the real web session cookie and lands the user in
// the app. Shared by password-only and post-2FA login.
func (h *Handler) completeWebLogin(w http.ResponseWriter, r *http.Request, user *model.User) {
	sess, err := h.auth.CreateSession(r.Context(), user, model.SessionWeb)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	h.clearPending2FA(w)
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    sess.ID,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   h.cfg.Web.SecureCookies,
	})
	h.audit.Record(r.Context(), user, user.Email, audit.LoginSuccess, "web", "", h.clientIP(r))
	http.Redirect(w, r, "/notebooks", http.StatusSeeOther)
}

// reissueSession mints a new session for user and replaces the cookie. Used
// after an action that deliberately revokes all of the account's sessions
// (2FA disable, self password reset) so the acting user stays signed in on a
// fresh session id instead of being bounced to /login with no explanation.
func (h *Handler) reissueSession(w http.ResponseWriter, r *http.Request, user *model.User) error {
	sess, err := h.auth.CreateSession(r.Context(), user, model.SessionWeb)
	if err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    sess.ID,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   h.cfg.Web.SecureCookies,
	})
	return nil
}

func (h *Handler) renderLoginError(w http.ResponseWriter, r *http.Request, msg string) {
	h.render(w, r, http.StatusUnauthorized, "login.html", "Sign in", nil, nil, msg)
}

func (h *Handler) handleLogout(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	// CSRF/origin already verified by the authed wrapper.
	if err := h.auth.Logout(r.Context(), sess.ID); err != nil {
		h.log.Error("web: logout failed", "err", err)
	}
	h.audit.Record(r.Context(), user, user.Email, audit.Logout, "web", "", h.clientIP(r))
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: h.cfg.Web.SecureCookies,
	})
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}
