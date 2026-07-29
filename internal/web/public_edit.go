package web

import (
	"errors"
	"net/http"
	"strconv"

	"curtisanalytical.com/noplin/internal/audit"
	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/ratelimit"
	"curtisanalytical.com/noplin/internal/serial"
	"curtisanalytical.com/noplin/internal/service"
	"curtisanalytical.com/noplin/internal/store"
)

// Anonymous editing of published notes (allow_anonymous_edit shares): a plain
// no-JS textarea form on the public page. Every gate the view path enforces is
// re-checked on both the form GET and the save POST; writes are CAS-guarded,
// rate limited before any database write, applied as the note's owner (so
// they sync like any other edit), and covered by a per-share undo snapshot
// the link's owner can restore.

// editableShare re-runs the public view gates plus the allow_anonymous_edit
// gate, rendering the appropriate failure state itself. A nil share on return
// means the response has been written. Non-editable shares answer exactly
// like unknown ones (404) so the flag's state is not probeable.
func (h *Handler) editableShare(w http.ResponseWriter, r *http.Request) (*model.Share, *model.Item) {
	id := r.PathValue("id")
	if !h.featureEnabled("publishing") {
		h.renderPublic(w, http.StatusNotFound, publicShareData{NotFound: true})
		return nil, nil
	}
	share, err := h.shares.PublicNoteShare(r.Context(), id)
	if err != nil {
		h.publicServerError(w, err)
		return nil, nil
	}
	if share == nil || !share.AllowAnonymousEdit {
		h.renderPublic(w, http.StatusNotFound, publicShareData{NotFound: true})
		return nil, nil
	}
	if share.ExpiresTime > 0 && h.now() > share.ExpiresTime {
		h.renderPublic(w, http.StatusOK, publicShareData{Expired: true})
		return nil, nil
	}
	if share.PasswordHash != "" && !h.isUnlocked(r, share) {
		h.renderPublic(w, http.StatusOK, publicShareData{Locked: true, ShareID: share.ID})
		return nil, nil
	}
	// Resolve by the share's immutable ItemID with a recipient-permission
	// re-check (Shares.ServableNote): the link fails closed the moment the
	// item is gone, its jop id drifts, or the publisher's access lapses, and
	// it can never be steered onto another owner's note.
	it, err := h.shares.ServableNote(r.Context(), share)
	if err != nil {
		h.publicServerError(w, err)
		return nil, nil
	}
	if it == nil {
		h.renderPublic(w, http.StatusNotFound, publicShareData{NotFound: true})
		return nil, nil
	}
	if it.JopEncryptionApplied {
		h.renderPublic(w, http.StatusOK, publicShareData{Encrypted: true})
		return nil, nil
	}
	return share, it
}

// handlePublicEdit (GET /shares/{id}/edit) renders the anonymous edit form.
func (h *Handler) handlePublicEdit(w http.ResponseWriter, r *http.Request) {
	share, it := h.editableShare(w, r)
	if share == nil {
		return
	}
	doc, err := serial.ParseDoc(it.Content)
	if err != nil {
		h.publicServerError(w, err)
		return
	}
	h.renderPublic(w, http.StatusOK, publicShareData{
		Title:           doc.Title,
		ShareID:         share.ID,
		EditMode:        true,
		EditBody:        doc.Body,
		BaseUpdatedTime: it.UpdatedTime,
	})
}

// handlePublicSave (POST /shares/{id}/save) applies an anonymous body edit.
func (h *Handler) handlePublicSave(w http.ResponseWriter, r *http.Request) {
	if !h.featureEnabled("publishing") {
		h.renderPublic(w, http.StatusNotFound, publicShareData{NotFound: true})
		return
	}
	if err := r.ParseForm(); err != nil || !h.sameOrigin(r) {
		h.renderPublic(w, http.StatusForbidden, publicShareData{NotFound: true})
		return
	}
	// Throttle before any lookup or write: this is an anonymous mutation
	// endpoint. Per IP, and per share so one link cannot be ground down from
	// many addresses. (sameOrigin is not a control here — a non-browser
	// client sets Origin freely.)
	if !h.limiter.Allow(ratelimit.EditIPKey(h.clientIP(r)), ratelimit.EditShareKey(r.PathValue("id"))) {
		w.Header().Set("Retry-After", "300")
		h.renderPublic(w, http.StatusTooManyRequests, publicShareData{NotFound: true})
		return
	}
	share, it := h.editableShare(w, r)
	if share == nil {
		return
	}
	cur := it.UpdatedTime
	base, err := strconv.ParseInt(r.PostFormValue("base_updated_time"), 10, 64)
	if err != nil {
		h.renderPublic(w, http.StatusBadRequest, publicShareData{NotFound: true})
		return
	}
	body := normalizeBody(r.PostFormValue("body"))
	doc, err := serial.ParseDoc(it.Content)
	if err != nil {
		h.publicServerError(w, err)
		return
	}
	conflictPage := func() {
		// Preserve the visitor's text; the refreshed BaseUpdatedTime means a
		// deliberate resave applies over the newer version.
		h.renderPublic(w, http.StatusConflict, publicShareData{
			Title: doc.Title, ShareID: share.ID, EditMode: true,
			EditBody: body, BaseUpdatedTime: cur, Conflict: true,
		})
	}
	if base != cur {
		conflictPage()
		return
	}
	// An anonymous editor authors the body but is not the note's owner, so the
	// "resource is referenced by the note" check that gates /shares/{id}/
	// resource/{id} would otherwise let them pull ANY of the owner's resources
	// by injecting a `:/id` link. Refuse a body that adds a reference the
	// current one lacks.
	if addsResourceRef(body, doc.Body) {
		h.renderPublic(w, http.StatusBadRequest, publicShareData{
			Title: doc.Title, ShareID: share.ID, EditMode: true,
			EditBody: body, BaseUpdatedTime: cur,
			EditError: "You can edit the text, but cannot add new attachments or images here.",
		})
		return
	}

	// Undo slot decision BEFORE the write: snapshot the current content
	// unless it is itself the product of the previous anonymous edit (so
	// consecutive anonymous edits keep the last owner-authored version).
	prev, err := h.st.Read().ShareEditBackupGet(r.Context(), share.ID)
	if err != nil {
		h.publicServerError(w, err)
		return
	}
	needSnapshot := prev == nil || prev.SourceUpdatedTime != cur
	preBody := it.Content

	// Body-only edit as the note's OWNER (title untouched): change rows are
	// recorded for the owner's audience, so the edit syncs to their clients
	// like any other write; quota is charged to the owner; the CAS guards
	// against a concurrent owner/sync write between our read and this save.
	doc.Body = body
	doc.SetProp("updated_time", serial.FormatTime(h.now()))
	owner, err := h.st.Read().UserByID(r.Context(), it.UserID)
	if err != nil {
		h.publicServerError(w, err)
		return
	}
	if owner == nil {
		h.renderPublic(w, http.StatusNotFound, publicShareData{NotFound: true})
		return
	}
	saved, err := h.items.SaveIfUnchanged(r.Context(), owner, share.NoteID+".md", doc.Bytes(), "", cur)
	switch {
	case errors.Is(err, service.ErrConflict):
		conflictPage()
		return
	case errors.Is(err, service.ErrTooLarge), errors.Is(err, service.ErrQuotaExceeded):
		h.renderPublic(w, http.StatusRequestEntityTooLarge, publicShareData{
			Title: doc.Title, ShareID: share.ID, EditMode: true,
			EditBody: body, BaseUpdatedTime: cur,
			EditError: "The edit is too large to save.",
		})
		return
	case err != nil:
		h.publicServerError(w, err)
		return
	}

	// Maintain the undo slot in one write after the save: source_updated_time
	// always advances to the just-saved stamp (the "last anonymous edit"
	// marker); the snapshot body refreshes only when the pre-edit content was
	// owner-authored.
	slot := &model.ShareEditBackup{ShareID: share.ID, SourceUpdatedTime: saved.UpdatedTime, CreatedTime: h.now()}
	if needSnapshot {
		slot.Body = preBody
	} else {
		slot.Body = prev.Body
		slot.CreatedTime = prev.CreatedTime
	}
	if err := h.st.WriteTx(r.Context(), func(q store.Q) error {
		return q.ShareEditBackupUpsert(r.Context(), slot)
	}); err != nil {
		h.publicServerError(w, err)
		return
	}
	h.audit.Record(r.Context(), nil, "", audit.PublishAnonEdit, share.ID, "", h.clientIP(r))
	http.Redirect(w, r, "/shares/"+share.ID, http.StatusSeeOther)
}
