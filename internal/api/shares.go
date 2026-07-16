package api

import (
	"net/http"

	"curtisanalytical.com/noplin/internal/model"
)

// Sharing (notebook shares, note publishing) is not implemented in v1; see
// README future directions. Clients probe these endpoints on every login,
// so they return the same empty collections the official server returns
// for a user with no shares.

func (s *Server) handleSharesList(w http.ResponseWriter, r *http.Request, user *model.User) {
	writeJSON(w, http.StatusOK, map[string]any{"items": []any{}, "has_more": false})
}

func (s *Server) handleShareUsersList(w http.ResponseWriter, r *http.Request, user *model.User) {
	writeJSON(w, http.StatusOK, map[string]any{"items": []any{}, "has_more": false})
}
