package api

import (
	"encoding/json"
	"net/http"

	"curtisanalytical.com/noplin/internal/model"
)

// lockJSON is the wire shape of a lock. Note the camelCase keys — unlike
// item objects, lock objects use camelCase throughout.
type lockJSON struct {
	ID          string           `json:"id"`
	Type        model.LockType   `json:"type"`
	ClientType  model.ClientType `json:"clientType"`
	ClientID    string           `json:"clientId"`
	UpdatedTime int64            `json:"updatedTime"`
}

func toLockJSON(l *model.Lock) lockJSON {
	return lockJSON{ID: l.ID, Type: l.Type, ClientType: l.ClientType, ClientID: l.ClientID, UpdatedTime: l.UpdatedTime}
}

type lockRequest struct {
	Type       model.LockType   `json:"type"`
	ClientType model.ClientType `json:"clientType"`
	ClientID   string           `json:"clientId"`
}

func (s *Server) handleLockAcquire(w http.ResponseWriter, r *http.Request, user *model.User) {
	var req lockRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeError(w, r, errBadRequest("invalid request body"))
		return
	}
	lock, err := s.locks.Acquire(r.Context(), user.ID, req.Type, req.ClientType, req.ClientID)
	if err != nil {
		s.writeError(w, r, mapServiceErr(err))
		return
	}
	writeJSON(w, http.StatusOK, toLockJSON(lock))
}

func (s *Server) handleLockList(w http.ResponseWriter, r *http.Request, user *model.User) {
	locks, err := s.locks.List(r.Context(), user.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	items := make([]lockJSON, 0, len(locks))
	for i := range locks {
		items = append(items, toLockJSON(&locks[i]))
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "has_more": false})
}

func (s *Server) handleLockRelease(w http.ResponseWriter, r *http.Request, user *model.User) {
	if err := s.locks.Release(r.Context(), user.ID, r.PathValue("name")); err != nil {
		s.writeError(w, r, mapServiceErr(err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{})
}
