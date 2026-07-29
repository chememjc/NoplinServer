package web

import (
	"context"
	"net/http"

	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/serial"
)

// handleResource streams a resource blob (note attachment) to its owner or a
// share recipient. Route: GET /resources/{resourceID}, authed.
//
// Access control is entirely the store's user_items scoping: both reads below
// go through the access-scoped queries (ItemByJopID / ItemByName join
// user_items on the requesting user), so a resource the user cannot sync is
// simply absent. Every failure mode — malformed id, nonexistent resource,
// someone else's resource, an id that is not a resource — collapses to the
// same 404, so the endpoint is not an existence oracle for other users' data.
//
// The response policy mirrors handlePublicResource and shares its helpers:
// only inert raster image types (isInlineImageMime — SVG deliberately
// excluded, it is an active document) are served inline with their declared
// Content-Type; everything else is an opaque octet-stream attachment. nosniff
// is always set so the declared type is also the effective one.
func (h *Handler) handleResource(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	resID := r.PathValue("resourceID")
	if !resourceIDRe.MatchString(resID) || len(resID) != 32 {
		http.NotFound(w, r)
		return
	}
	ctx := r.Context()

	// Resource metadata item: <32hex>.md with jop_type 4. Access-scoped; a
	// missing row and a row the user cannot see are indistinguishable.
	meta, err := h.st.Read().ItemByJopID(ctx, user.ID, resID)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	var blob *model.Item
	if meta != nil && meta.JopType == model.JopResource {
		// Raw blob item: ".resource/<32hex>". Also access-scoped.
		blob, err = h.st.Read().ItemByName(ctx, user.ID, ".resource/"+resID)
		if err != nil {
			h.serverError(w, r, err)
			return
		}
	} else {
		meta = nil
	}
	if meta == nil || blob == nil {
		// Note-user-share fallback: a recipient of a web-only note share may
		// fetch resources REFERENCED BY that shared note (the reference check
		// is the authorization — never arbitrary owner resources), resolved
		// under the note owner's scope. Cost is proportional to the viewer's
		// note-share count, only on requests the normal path cannot serve.
		meta, blob, err = h.noteShareResource(ctx, user.ID, resID)
		if err != nil {
			h.serverError(w, r, err)
			return
		}
	}
	if meta == nil || blob == nil {
		http.NotFound(w, r)
		return
	}

	// Best-effort mime + display title from the resource metadata. Both are
	// uploader-controlled; the mime only takes effect through the shared
	// allowlist and the title only after sanitization to a safe filename.
	mime, title := "", ""
	if doc, err := serial.ParseDoc(meta.Content); err == nil {
		title = doc.Title
		if m, ok := doc.GetProp("mime"); ok {
			mime = m
		}
	}

	w.Header().Set("X-Content-Type-Options", "nosniff")
	// Attachments are per-user private content behind a session cookie; they
	// must never land in a shared or proxy cache.
	w.Header().Set("Cache-Control", "private, no-store")
	if isInlineImageMime(mime) {
		w.Header().Set("Content-Type", mime)
		w.Header().Set("Content-Disposition", "inline")
	} else {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", `attachment; filename="`+attachmentFilename(title, resID)+`"`)
	}
	w.WriteHeader(http.StatusOK)
	w.Write(blob.Content)
}

// noteShareResource resolves a resource for a note-user-share recipient: it
// is served only when one of the viewer's accepted shared notes actually
// references it (`:/<id>` in the body, the same rule the public share page
// uses), and both halves load under the note owner's scope — so the grant
// dies with the share or the note. (nil, nil, nil) when nothing matches.
func (h *Handler) noteShareResource(ctx context.Context, viewerID, resID string) (*model.Item, *model.Item, error) {
	grants, err := h.st.Read().NoteUserSharesForViewer(ctx, viewerID)
	if err != nil {
		return nil, nil, err
	}
	for i := range grants {
		sh := &grants[i].Share
		note, err := h.st.Read().ItemByJopID(ctx, sh.OwnerID, sh.NoteID)
		if err != nil {
			return nil, nil, err
		}
		if note == nil || note.JopEncryptionApplied || !noteReferencesResource(note, resID) {
			continue
		}
		meta, err := h.st.Read().ItemByJopID(ctx, sh.OwnerID, resID)
		if err != nil {
			return nil, nil, err
		}
		if meta == nil || meta.JopType != model.JopResource {
			continue
		}
		// The blob lives under the resource OWNER's namespace (for
		// shared-notebook resources that is the uploader, not necessarily
		// the note owner).
		blob, err := h.st.Read().ItemByName(ctx, meta.UserID, ".resource/"+resID)
		if err != nil {
			return nil, nil, err
		}
		if blob != nil {
			return meta, blob, nil
		}
	}
	return nil, nil, nil
}

// attachmentFilename derives a Content-Disposition filename from the
// resource's metadata title, sanitized to [A-Za-z0-9._-] (slugRe, the same
// rule the JEX export filename uses) so it can never break out of the quoted
// header value, capped, and falling back to the resource id when the title
// yields nothing usable.
func attachmentFilename(title, resID string) string {
	name := slugRe.ReplaceAllString(title, "")
	if len(name) > 80 {
		name = name[:80]
	}
	// Strip leading dots so a title like "..." cannot produce a hidden or
	// empty-looking filename.
	for len(name) > 0 && name[0] == '.' {
		name = name[1:]
	}
	if name == "" {
		name = resID
	}
	return name
}
