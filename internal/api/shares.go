package api

import (
	"encoding/json"
	"net/http"

	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/ratelimit"
)

// userJSON is the {id,email} sub-object embedded in share responses.
type userJSON struct {
	ID    string `json:"id"`
	Email string `json:"email"`
}

// shareJSON is the object output for a created/listed share.
type shareJSON struct {
	ID          string          `json:"id"`
	Type        model.ShareType `json:"type"`
	FolderID    string          `json:"folder_id,omitempty"`
	NoteID      string          `json:"note_id,omitempty"`
	MasterKeyID string          `json:"master_key_id,omitempty"`
	User        *userJSON       `json:"user,omitempty"`
}

func toShareJSON(sh *model.Share) shareJSON {
	return shareJSON{
		ID: sh.ID, Type: sh.Type, FolderID: sh.FolderID, NoteID: sh.NoteID,
		MasterKeyID: sh.MasterKeyID,
	}
}

type shareCreateRequest struct {
	FolderID    string `json:"folder_id"`
	NoteID      string `json:"note_id"`
	Password    string `json:"password"`
	ExpiresTime int64  `json:"expires_time"`
	Recursive   bool   `json:"recursive"`
	MasterKeyID string `json:"master_key_id"`
}

// handleShareCreate: POST /api/shares. A folder_id creates a collaborative
// folder share; a note_id publishes a public note link.
func (s *Server) handleShareCreate(w http.ResponseWriter, r *http.Request, user *model.User) {
	var req shareCreateRequest
	if err := decodeJSON(r, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	var (
		share *model.Share
		err   error
	)
	switch {
	case req.FolderID != "":
		if !s.featureEnabled("folder_sharing") {
			s.writeError(w, r, errForbidden("Folder sharing is disabled on this server"))
			return
		}
		share, err = s.shares.CreateFolderShare(r.Context(), user, req.FolderID, req.MasterKeyID)
	case req.NoteID != "":
		if !s.featureEnabled("publishing") {
			s.writeError(w, r, errForbidden("Note publishing is disabled on this server"))
			return
		}
		// Anonymous editing is a web-managed option (the request shape stays
		// exactly what Joplin clients send), so API publishes never enable it;
		// nor do they retain the password in cleartext (storePlaintext=false)
		// — a sync client publishing with a password keeps only the hash.
		share, err = s.shares.PublishNote(r.Context(), user, req.NoteID, req.Password, req.ExpiresTime, false, false)
	default:
		s.writeError(w, r, errBadRequest("folder_id or note_id is required"))
		return
	}
	if err != nil {
		s.writeError(w, r, mapServiceErr(err))
		return
	}
	writeJSON(w, http.StatusOK, toShareJSON(share))
}

// handleSharesList: GET /api/shares. Lists the requester's owned shares plus
// the folder shares they participate in (accepted memberships), each share
// carrying its OWNER as the user object. The participated half is
// load-bearing wire compatibility: the client's share-consistency check
// treats a local shared folder whose share is absent from this list as
// orphaned and "leaves" it — deleting the folder locally AND remotely. Real
// Joplin Server returns owned + participated; so must we.
func (s *Server) handleSharesList(w http.ResponseWriter, r *http.Request, user *model.User) {
	shares, err := s.shares.SharesFor(r.Context(), user)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	owner := &userJSON{ID: user.ID, Email: user.Email}
	items := make([]shareJSON, 0, len(shares))
	for i := range shares {
		sj := toShareJSON(&shares[i])
		sj.User = owner
		items = append(items, sj)
	}
	invites, err := s.shares.IncomingInvitations(r.Context(), user)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	for i := range invites {
		if invites[i].ShareUser.Status != model.ShareAccepted {
			continue
		}
		sj := toShareJSON(&invites[i].Share)
		sj.User = &userJSON{ID: invites[i].Share.OwnerID, Email: invites[i].OwnerEmail}
		items = append(items, sj)
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "has_more": false})
}

// handleShareGet: GET /api/shares/{id}. PUBLIC — no session. Only published
// (type-1) note shares are returned; folder shares 404.
func (s *Server) handleShareGet(w http.ResponseWriter, r *http.Request) {
	// The kill switch must darken existing links, not merely stop new ones —
	// an admin turning publishing off after an incident expects exposure to
	// stop, and 404 is what an unpublished note already returns.
	if !s.featureEnabled("publishing") {
		s.writeError(w, r, errNotFound("Not found"))
		return
	}
	ip := s.trust.From(r)
	shareID := r.PathValue("id")
	if s.pubShareLimiter != nil && !s.pubShareLimiter.Allow(ratelimit.PublicShareIPKey(ip), ratelimit.PublicShareIDKey(shareID)) {
		s.rateLimitHit(r, "public_share", "GET /api/shares/{id}")
		w.Header().Set("Retry-After", "300")
		s.writeError(w, r, &Error{HTTPCode: http.StatusTooManyRequests, Message: "Too many requests. Please try again later."})
		return
	}
	share, err := s.shares.PublicNoteShare(r.Context(), shareID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if share == nil {
		s.writeError(w, r, errNotFound("Not found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id": share.ID, "type": share.Type, "note_id": share.NoteID,
	})
}

// handleShareDelete: DELETE /api/shares/{id}. Owner unshare/unpublish.
func (s *Server) handleShareDelete(w http.ResponseWriter, r *http.Request, user *model.User) {
	if err := s.shares.DeleteShare(r.Context(), user, r.PathValue("id")); err != nil {
		s.writeError(w, r, mapServiceErr(err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{})
}

type shareUserAddRequest struct {
	Email     string `json:"email"`
	CanWrite  *bool  `json:"can_write"`
	MasterKey string `json:"master_key"`
}

// handleShareUserAdd: POST /api/shares/{id}/users. Invite a recipient.
func (s *Server) handleShareUserAdd(w http.ResponseWriter, r *http.Request, user *model.User) {
	if !s.featureEnabled("folder_sharing") {
		s.writeError(w, r, errForbidden("Folder sharing is disabled on this server"))
		return
	}
	// See web.inviteActorKey: the invite response necessarily reveals whether
	// an address has an account, so throttle per inviter to keep that from
	// being a bulk enumeration channel.
	if !s.limiter.Allow(ratelimit.InviteActorKey(user.ID)) {
		w.Header().Set("Retry-After", "300")
		s.writeError(w, r, &Error{HTTPCode: http.StatusTooManyRequests, Message: "Too many invitations. Please try again later."})
		return
	}
	var req shareUserAddRequest
	if err := decodeJSON(r, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.Email == "" {
		s.writeError(w, r, errBadRequest("email is required"))
		return
	}
	canWrite := true
	if req.CanWrite != nil {
		canWrite = *req.CanWrite
	}
	su, err := s.shares.AddRecipient(r.Context(), user, r.PathValue("id"), req.Email, canWrite, req.MasterKey)
	if err != nil {
		s.writeError(w, r, mapServiceErr(err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id": su.ID, "status": su.Status, "can_write": su.CanWrite,
	})
}

// handleShareRecipientsList: GET /api/shares/{id}/users. Owner lists recipients.
func (s *Server) handleShareRecipientsList(w http.ResponseWriter, r *http.Request, user *model.User) {
	// FolderRecipients (not the type-agnostic Recipients, which the web reuses
	// for note-user shares) enforces that only a FOLDER share's members ever
	// cross the sync wire: a type-100 share id answers like an unknown one.
	recips, err := s.shares.FolderRecipients(r.Context(), user, r.PathValue("id"))
	if err != nil {
		s.writeError(w, r, mapServiceErr(err))
		return
	}
	items := make([]map[string]any, 0, len(recips))
	for i := range recips {
		su := recips[i].ShareUser
		items = append(items, map[string]any{
			"id": su.ID, "status": su.Status, "can_write": su.CanWrite,
			"user": userJSON{ID: su.UserID, Email: recips[i].UserEmail},
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "has_more": false})
}

// handleShareUsersList: GET /api/share_users. The requester's incoming
// invitations, each joined with the share and its owner.
func (s *Server) handleShareUsersList(w http.ResponseWriter, r *http.Request, user *model.User) {
	invites, err := s.shares.IncomingInvitations(r.Context(), user)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	items := make([]map[string]any, 0, len(invites))
	for i := range invites {
		su := invites[i].ShareUser
		sh := invites[i].Share
		items = append(items, map[string]any{
			"id": su.ID, "status": su.Status, "master_key": su.MasterKey, "can_write": su.CanWrite,
			"share": map[string]any{
				"id": sh.ID, "folder_id": sh.FolderID, "type": sh.Type,
				"user": userJSON{ID: sh.OwnerID, Email: invites[i].OwnerEmail},
			},
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "has_more": false})
}

type shareUserRespondRequest struct {
	Status model.ShareUserStatus `json:"status"`
}

// handleShareUserRespond: PATCH /api/share_users/{id}. The invitee accepts
// (status 1) or rejects (status 2) an invitation.
func (s *Server) handleShareUserRespond(w http.ResponseWriter, r *http.Request, user *model.User) {
	var req shareUserRespondRequest
	if err := decodeJSON(r, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	var accept bool
	switch req.Status {
	case model.ShareAccepted:
		// Accepting grants access to the owner's items, so the kill switch
		// applies here as it does to create/invite. Rejecting stays open.
		if !s.featureEnabled("folder_sharing") {
			s.writeError(w, r, errForbidden("Folder sharing is disabled on this server"))
			return
		}
		accept = true
	case model.ShareRejected:
		accept = false
	default:
		s.writeError(w, r, errBadRequest("status must be 1 (accept) or 2 (reject)"))
		return
	}
	if err := s.shares.Respond(r.Context(), user, r.PathValue("id"), accept); err != nil {
		s.writeError(w, r, mapServiceErr(err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{})
}

// handleShareUserDelete: DELETE /api/share_users/{id}. Either the invitee
// leaving or the share owner removing a recipient; the service authorizes both.
func (s *Server) handleShareUserDelete(w http.ResponseWriter, r *http.Request, user *model.User) {
	if err := s.shares.RemoveShareUser(r.Context(), user, r.PathValue("id")); err != nil {
		s.writeError(w, r, mapServiceErr(err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{})
}

// handleUserPublicKey: GET /api/users/{email}/public_key. Returns the user's
// published ppk (from their info.json), for sealing folder-share keys. The
// response's "id" is the ppk's own id, not the user's account id: the client
// stamps it into the sealed master-key JSON as ppkId and rejects unsealing
// when it doesn't match the recipient's real ppk id.
func (s *Server) handleUserPublicKey(w http.ResponseWriter, r *http.Request, _ *model.User) {
	ppk, err := s.shares.PublicKeyForEmail(r.Context(), r.PathValue("email"))
	if err != nil {
		s.writeError(w, r, mapServiceErr(err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id": ppk.PpkID, "keySize": ppk.KeySize, "publicKey": ppk.PublicKey,
	})
}

// decodeJSON reads a JSON request body into v. An empty body is treated as an
// empty object so optional-field requests need not send one.
func decodeJSON(r *http.Request, v any) error {
	if r.Body == nil {
		return nil
	}
	err := json.NewDecoder(r.Body).Decode(v)
	if err != nil && err.Error() == "EOF" {
		return nil
	}
	if err != nil {
		return errBadRequest("invalid request body")
	}
	return nil
}
