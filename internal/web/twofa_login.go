package web

import (
	"net/http"

	"curtisanalytical.com/noplin/internal/ratelimit"
)

// login2FAData feeds login_2fa.html. Email, when known, is rendered into a
// visually-hidden autocomplete="username" input so password managers
// associate this second step with the right saved login (multi-step sign-in
// guidance from Apple/WebKit; also read by Bitwarden/1Password). Error is the
// re-render message — its wording must never contain "recovery" or "backup",
// which password managers treat as recovery-code markers that DISQUALIFY the
// field from one-time-code autofill (see the hint below the form instead).
type login2FAData struct {
	Email string
	Error string
}

// pending2FAEmail resolves the pending user's email for the hidden username
// field. Best-effort: any failure just omits the hint, never blocks the page.
func (h *Handler) pending2FAEmail(r *http.Request, userID string) string {
	user, err := h.st.Read().UserByID(r.Context(), userID)
	if err != nil || user == nil {
		return ""
	}
	return user.Email
}

// handleLogin2FAForm shows the second-factor code entry page. It requires a
// valid pending-2FA cookie (set after a correct password).
func (h *Handler) handleLogin2FAForm(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.readPending2FA(r)
	if !ok {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	// The page embeds the pending account's email (hidden username field for
	// password managers); keep it out of shared caches and disk cache.
	w.Header().Set("Cache-Control", "private, no-store")
	h.render(w, r, http.StatusOK, "login_2fa.html", "Two-factor authentication", nil, nil,
		login2FAData{Email: h.pending2FAEmail(r, userID)})
}

// handleLogin2FA verifies a TOTP or recovery code and completes login.
func (h *Handler) handleLogin2FA(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		h.forbidden(w, r, "Malformed form submission.")
		return
	}
	if !h.sameOrigin(r) {
		h.forbidden(w, r, "Request origin rejected.")
		return
	}
	userID, ok := h.readPending2FA(r)
	if !ok {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	// Failure re-renders embed the account email like the GET form does.
	w.Header().Set("Cache-Control", "private, no-store")
	// Rate-limit second-factor guesses per IP and per account, same budget as
	// password login. The account key is the user id here: the password was
	// already proven, so unlike the login form there is no enumeration concern
	// and no third party can burn this budget.
	if !h.limiter.Allow(ratelimit.TwoFAIPKey(h.clientIP(r)), ratelimit.TwoFAUserKey(userID)) {
		h.render(w, r, http.StatusTooManyRequests, "login_2fa.html", "Two-factor authentication",
			nil, nil, login2FAData{
				Email: h.pending2FAEmail(r, userID),
				Error: "Too many attempts. Please wait a few minutes and try again.",
			})
		return
	}

	user, err := h.st.Read().UserByID(r.Context(), userID)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	if user == nil || !user.Enabled || !user.TOTPEnabled {
		h.clearPending2FA(w)
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}

	code := r.PostFormValue("code")
	valid, err := h.twofa.VerifyLogin(r.Context(), user, code)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	if !valid {
		// Wording constraint: no "recovery"/"backup" here — this renders above
		// the code field and would flip password managers' recovery-code
		// disqualifier exactly when the user wants autofill on retry.
		h.render(w, r, http.StatusUnauthorized, "login_2fa.html", "Two-factor authentication",
			nil, nil, login2FAData{
				Email: user.Email,
				Error: "That code wasn't valid. Check your authenticator app and try again.",
			})
		return
	}
	h.completeWebLogin(w, r, user)
}
