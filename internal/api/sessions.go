package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"curtisanalytical.com/noplin/internal/audit"
	"curtisanalytical.com/noplin/internal/model"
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
	if !s.limiter.allow(ip) {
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

	sess, user, err := s.auth.Login(r.Context(), req.Email, req.Password, model.SessionAPI)
	if errors.Is(err, service.ErrBadCredentials) {
		s.audit.Record(r.Context(), nil, req.Email, audit.LoginFailure, "api", "bad credentials", ip)
		s.writeError(w, r, errForbidden("Invalid email or password"))
		return
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit.Record(r.Context(), user, user.Email, audit.LoginSuccess, "api", "", ip)
	writeJSON(w, http.StatusOK, map[string]string{"id": sess.ID, "user_id": user.ID})
}
