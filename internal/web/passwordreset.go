package web

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	"curtisanalytical.com/noplin/internal/email"
	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/ratelimit"
	"curtisanalytical.com/noplin/internal/store"
)

// resetTokenTTL bounds how long an emailed reset link is valid.
const resetTokenTTL = time.Hour

// hashResetToken returns the SHA-256 hex of a raw reset token. The token is
// high-entropy random, so a fast hash is sufficient (unlike passwords).
func hashResetToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func (h *Handler) handleForgotForm(w http.ResponseWriter, r *http.Request) {
	if user, _, _ := h.session(r); user != nil {
		http.Redirect(w, r, "/notebooks", http.StatusSeeOther)
		return
	}
	if !h.featureEnabled("smtp") {
		h.render(w, r, http.StatusOK, "forgot.html", "Forgot password", nil, nil,
			forgotData{Unconfigured: true})
		return
	}
	h.render(w, r, http.StatusOK, "forgot.html", "Forgot password", nil, nil, forgotData{})
}

type forgotData struct {
	Unconfigured bool
	Sent         bool
}

func (h *Handler) handleForgot(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		h.forbidden(w, r, "Malformed form submission.")
		return
	}
	if !h.sameOrigin(r) {
		h.forbidden(w, r, "Request origin rejected.")
		return
	}
	if !h.featureEnabled("smtp") {
		h.render(w, r, http.StatusOK, "forgot.html", "Forgot password", nil, nil,
			forgotData{Unconfigured: true})
		return
	}
	emailAddr := strings.TrimSpace(r.PostFormValue("email"))
	// Per-IP bounds the overall flood; per-address stops a distributed
	// attacker from mail-bombing one user's inbox with reset links.
	if !h.limiter.Allow(ratelimit.ForgotIPKey(h.clientIP(r)), ratelimit.ResetAccountKey(emailAddr)) {
		h.render(w, r, http.StatusTooManyRequests, "forgot.html", "Forgot password", nil, nil,
			forgotData{Sent: true}) // don't reveal rate-limit state distinctly
		return
	}

	// Always respond identically to avoid user enumeration — including in
	// latency. Issuing the token performs a DELETE, an INSERT and a full SMTP
	// conversation, so doing it inline makes a known address measurably slower
	// to answer than an unknown one however uniform the rendered body is.
	if emailAddr != "" {
		h.background(r, "password-reset", func(ctx context.Context) error {
			return h.issueResetToken(ctx, emailAddr)
		})
	}
	h.render(w, r, http.StatusOK, "forgot.html", "Forgot password", nil, nil, forgotData{Sent: true})
}

// issueResetToken creates and emails a reset link if the address maps to an
// enabled user. Any lookup miss is a silent no-op (no enumeration).
func (h *Handler) issueResetToken(ctx context.Context, emailAddr string) error {
	user, err := h.st.Read().UserByEmail(ctx, emailAddr)
	if err != nil || user == nil || !user.Enabled {
		return err
	}
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return err
	}
	raw := hex.EncodeToString(b[:])
	now := h.now()
	tok := &model.PasswordResetToken{
		ID:          model.NewID(),
		UserID:      user.ID,
		TokenHash:   hashResetToken(raw),
		ExpiresTime: now + resetTokenTTL.Milliseconds(),
		CreatedTime: now,
	}
	if err := h.st.WriteTx(ctx, func(q store.Q) error {
		// Invalidate any outstanding tokens, then store the new one.
		if err := q.DeletePasswordResetTokensByUser(ctx, user.ID); err != nil {
			return err
		}
		return q.CreatePasswordResetToken(ctx, tok)
	}); err != nil {
		return err
	}
	resetURL := strings.TrimRight(h.cfg.BaseURL, "/") + "/reset/" + raw
	return email.SendPasswordReset(h.mailer, user.Email, resetURL, h.appName())
}

type resetData struct {
	Token string
	Error string
}

// lookupResetToken validates a raw token and returns its (unused, unexpired)
// row, or nil.
func (h *Handler) lookupResetToken(ctx context.Context, raw string) (*model.PasswordResetToken, error) {
	if raw == "" {
		return nil, nil
	}
	tok, err := h.st.Read().PasswordResetTokenByHash(ctx, hashResetToken(raw))
	if err != nil {
		return nil, err
	}
	if tok == nil || tok.Used || h.now() > tok.ExpiresTime {
		return nil, nil
	}
	return tok, nil
}

func (h *Handler) handleResetForm(w http.ResponseWriter, r *http.Request) {
	raw := r.PathValue("token")
	tok, err := h.lookupResetToken(r.Context(), raw)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	if tok == nil {
		h.render(w, r, http.StatusBadRequest, "reset.html", "Reset password", nil, nil,
			resetData{Error: "This reset link is invalid or has expired. Request a new one."})
		return
	}
	h.render(w, r, http.StatusOK, "reset.html", "Reset password", nil, nil, resetData{Token: raw})
}

func (h *Handler) handleReset(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		h.forbidden(w, r, "Malformed form submission.")
		return
	}
	if !h.sameOrigin(r) {
		h.forbidden(w, r, "Request origin rejected.")
		return
	}
	raw := r.PathValue("token")
	tok, err := h.lookupResetToken(r.Context(), raw)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	if tok == nil {
		h.render(w, r, http.StatusBadRequest, "reset.html", "Reset password", nil, nil,
			resetData{Error: "This reset link is invalid or has expired. Request a new one."})
		return
	}
	password := r.PostFormValue("password")
	if len(password) < MinPasswordLen {
		h.render(w, r, http.StatusOK, "reset.html", "Reset password", nil, nil,
			resetData{Token: raw, Error: "Choose a password of at least 8 characters."})
		return
	}
	// Reject reuse of the current password, so an emailed reset (which also
	// clears any must_change_password flag) cannot re-set a temporary
	// password to itself. Benign TOCTOU against the tx below: worst case is a
	// reuse slipping through an impossibly narrow race on the user's own row.
	if cur, _ := h.st.Read().UserByID(r.Context(), tok.UserID); cur != nil &&
		bcrypt.CompareHashAndPassword([]byte(cur.PasswordHash), []byte(password)) == nil {
		h.render(w, r, http.StatusOK, "reset.html", "Reset password", nil, nil,
			resetData{Token: raw, Error: "Choose a password different from your current one."})
		return
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcryptCost)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	err = h.st.WriteTx(r.Context(), func(q store.Q) error {
		u, err := q.UserByID(r.Context(), tok.UserID)
		if err != nil || u == nil {
			return err
		}
		u.PasswordHash = string(hash)
		// The user just proved mailbox control and chose their own password:
		// any admin-issued must-change flag is satisfied.
		u.MustChangePassword = false
		u.UpdatedTime = h.now()
		if err := q.UpdateUser(r.Context(), u); err != nil {
			return err
		}
		if err := q.MarkPasswordResetTokenUsed(r.Context(), tok.ID); err != nil {
			return err
		}
		// Revoke every existing session for the account: a reset credential
		// must evict outstanding logins.
		return q.DeleteSessionsByUser(r.Context(), tok.UserID)
	})
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	h.setFlash(w, "Your password has been reset. Please sign in.")
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}
