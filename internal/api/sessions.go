package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"curtisanalytical.com/noplin/internal/audit"
	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/ratelimit"
	"curtisanalytical.com/noplin/internal/service"
)

type sessionRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

// handleSessionCreate implements POST /api/sessions: email/password in,
// {id, user_id} out. The id becomes the client's X-API-AUTH value.
func (s *Server) handleSessionCreate(w http.ResponseWriter, r *http.Request) {
	ip := s.trust.From(r)
	if !s.limiter.Allow(ratelimit.LoginIPKey(ip)) {
		w.Header().Set("Retry-After", "300")
		s.writeError(w, r, &Error{HTTPCode: http.StatusTooManyRequests, Message: "Too many login attempts. Please try again later."})
		return
	}

	var req sessionRequest
	ct := r.Header.Get("Content-Type")
	switch {
	case strings.HasPrefix(ct, "application/json"), ct == "":
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			s.writeError(w, r, errBadRequest("invalid request body"))
			return
		}
	default:
		if err := r.ParseForm(); err != nil {
			s.writeError(w, r, errBadRequest("invalid request body"))
			return
		}
		req.Email = r.PostFormValue("email")
		req.Password = r.PostFormValue("password")
	}

	// Per-account throttling on the FAILURE path only — see the long comment
	// in web/auth.go. Gating before verification would let anyone who knows an
	// email address lock its owner out; this way a correct password always
	// works and only failed guesses are rate-limited. The limiter instance is
	// shared with the web UI (wired in cmd/noplin/serve.go), so the two
	// surfaces draw on one budget per account rather than two.
	acctKey := ratelimit.LoginAccountKey(req.Email)
	sess, user, err := s.auth.Login(r.Context(), req.Email, req.Password, model.SessionAPI)
	if errors.Is(err, service.ErrBadCredentials) {
		s.limiter.Record(acctKey)
		s.audit.Record(r.Context(), nil, req.Email, audit.LoginFailure, "api", "bad credentials", ip)
		if !s.limiter.Allowed(acctKey) {
			w.Header().Set("Retry-After", "300")
			s.writeError(w, r, &Error{HTTPCode: http.StatusTooManyRequests, Message: "Too many failed attempts for this account. Please try again later."})
			return
		}
		s.writeError(w, r, errForbidden("Invalid email or password"))
		return
	}
	if errors.Is(err, service.ErrPasswordChangeRequired) {
		// The password was CORRECT, so this is not a failed guess: no limiter
		// hit, and the message may safely differ from bad-credentials (only a
		// caller already holding the credential can observe it). 403 is the
		// auth-failure code Joplin clients surface to the user.
		s.audit.Record(r.Context(), nil, req.Email, audit.LoginFailure, "api", "password change required", ip)
		s.writeError(w, r, errForbidden("Your password must be changed before you can sync. Sign in to the web interface, set a new password, then try again."))
		return
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.limiter.Reset(acctKey)
	s.audit.Record(r.Context(), user, user.Email, audit.LoginSuccess, "api", "", ip)
	writeJSON(w, http.StatusOK, map[string]string{"id": sess.ID, "user_id": user.ID})
}
