package web

import (
	"net/http"
)

// handleLogin2FAForm shows the second-factor code entry page. It requires a
// valid pending-2FA cookie (set after a correct password).
func (h *Handler) handleLogin2FAForm(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.readPending2FA(r); !ok {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	h.render(w, r, http.StatusOK, "login_2fa.html", "Two-factor authentication", nil, nil, nil)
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
	// Rate-limit second-factor guesses per IP, same budget as password login.
	if !h.limiter.allow(h.clientIP(r)) {
		h.render(w, r, http.StatusTooManyRequests, "login_2fa.html", "Two-factor authentication",
			nil, nil, "Too many attempts. Please wait a few minutes and try again.")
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
		h.render(w, r, http.StatusUnauthorized, "login_2fa.html", "Two-factor authentication",
			nil, nil, "Invalid code. Enter your authenticator code or a recovery code.")
		return
	}
	h.completeWebLogin(w, r, user)
}
