package api

import (
	"encoding/json"
	"net/http"

	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/store"
)

// handleEvents implements POST /api/events. Only "syncStart" is recognized
// (a no-op the client fires at the start of a sync); anything else is 404,
// matching the official server.
func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request, user *model.User) {
	var req struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeError(w, r, errBadRequest("invalid request body"))
		return
	}
	if req.Name != "syncStart" {
		s.writeError(w, r, errNotFound("unknown event name"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{})
}

// handleDebug implements POST /api/debug, available only with env="dev".
// clearKeyValues drops the user's locks, which is what the client's
// clearRoot flow expects of it.
func (s *Server) handleDebug(w http.ResponseWriter, r *http.Request, user *model.User) {
	var req struct {
		Action string `json:"action"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeError(w, r, errBadRequest("invalid request body"))
		return
	}
	switch req.Action {
	case "clearKeyValues":
		err := s.st.WriteTx(r.Context(), func(q store.Q) error {
			return q.DeleteLocksBefore(r.Context(), user.ID, int64(1)<<62)
		})
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{})
	default:
		s.writeError(w, r, errBadRequest("unknown debug action"))
	}
}
