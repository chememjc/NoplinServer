package web

import (
	"context"
	"errors"
	"html/template"
	"net/http"
	"sort"
	"strings"

	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/serial"
	"curtisanalytical.com/noplin/internal/service"
)

// folderNode is a notebook in the sidebar tree.
type folderNode struct {
	JopID    string
	Title    string
	ParentID string
	Children []*folderNode
}

// noteRef is a note entry in a notebook's note list.
type noteRef struct {
	JopID     string
	Title     string
	Published bool // has a public publish link (globe badge)
}

// loadFolders lists every folder (jop_type=2) and parses its content once to
// recover the title, returning a flat slice sorted by title.
func (h *Handler) loadFolders(ctx context.Context, userID string) ([]*folderNode, error) {
	metas, err := h.st.Read().ItemMetasByJopType(ctx, userID, model.JopFolder)
	if err != nil {
		return nil, err
	}
	nodes := make([]*folderNode, 0, len(metas))
	for i := range metas {
		m := &metas[i]
		title := m.JopID
		if it, err := h.st.Read().ItemByName(ctx, userID, m.Name); err == nil && it != nil {
			if doc, err := serial.ParseDoc(it.Content); err == nil {
				title = doc.Title
			}
		}
		nodes = append(nodes, &folderNode{JopID: m.JopID, Title: title, ParentID: m.JopParentID})
	}
	sort.Slice(nodes, func(i, j int) bool {
		return strings.ToLower(nodes[i].Title) < strings.ToLower(nodes[j].Title)
	})
	return nodes, nil
}

// buildTree assembles a parent/child forest from flat folder nodes. Folders
// whose parent is missing (or empty) become roots.
func buildTree(nodes []*folderNode) []*folderNode {
	byID := make(map[string]*folderNode, len(nodes))
	for _, n := range nodes {
		byID[n.JopID] = n
	}
	var roots []*folderNode
	for _, n := range nodes {
		if parent, ok := byID[n.ParentID]; ok && n.ParentID != "" {
			parent.Children = append(parent.Children, n)
		} else {
			roots = append(roots, n)
		}
	}
	return roots
}

// notesInFolder lists notes whose parent is folderJopID, with titles.
func (h *Handler) notesInFolder(ctx context.Context, userID, folderJopID string) ([]noteRef, error) {
	metas, err := h.st.Read().ItemMetasByJopType(ctx, userID, model.JopNote)
	if err != nil {
		return nil, err
	}
	var refs []noteRef
	for i := range metas {
		m := &metas[i]
		if m.JopParentID != folderJopID {
			continue
		}
		title := m.JopID
		if it, err := h.st.Read().ItemByName(ctx, userID, m.Name); err == nil && it != nil {
			if doc, err := serial.ParseDoc(it.Content); err == nil && doc.Title != "" {
				title = doc.Title
			}
		}
		refs = append(refs, noteRef{JopID: m.JopID, Title: title})
	}
	// Annotate each note with its publish status for the row badge (personal
	// scale: one cheap lookup per visible note).
	for i := range refs {
		pub, err := h.st.Read().ShareByNote(ctx, userID, refs[i].JopID)
		if err != nil {
			return nil, err
		}
		refs[i].Published = pub != nil
	}
	sort.Slice(refs, func(i, j int) bool {
		return strings.ToLower(refs[i].Title) < strings.ToLower(refs[j].Title)
	})
	return refs, nil
}

// folderShareView is a root notebook plus its (optional) folder-share state,
// driving the "Sharing" section on the notebooks page.
type folderShareView struct {
	JopID      string
	Title      string
	Share      *model.Share            // nil => not shared yet
	Recipients []service.ShareUserView // recipients when shared
}

type notebooksData struct {
	Tree          []*folderNode
	SelectedID    string
	SelectedTitle string
	Notes         []noteRef
	// Sharing (deliverable 4).
	FolderShares []folderShareView
	Invitations  []service.InvitationView
	// SharingOpen reopens the sharing/invitations <details> panels right after
	// a share mutation redirects back here (see shares.go's ?sharing=1 query).
	SharingOpen bool
	// HasPendingInvites forces the invitations panel open even without
	// ?sharing=1: a pending invitation must never hide behind a closed panel.
	HasPendingInvites bool
}

// sidebarData drives the persistent notebooks sidebar rendered by
// templates/foldertree.html's "sidebar" block on every note-centric page.
type sidebarData struct {
	Tree       []*folderNode
	SelectedID string
}

// sidebarFor loads the folder tree for the sidebar. On error it logs and
// returns nil so the page still renders (without a sidebar) instead of 500ing.
func (h *Handler) sidebarFor(ctx context.Context, userID, selected string) *sidebarData {
	folders, err := h.loadFolders(ctx, userID)
	if err != nil {
		h.log.Error("web: sidebar folder load failed", "userID", userID, "err", err)
		return nil
	}
	return &sidebarData{Tree: buildTree(folders), SelectedID: selected}
}

func (h *Handler) handleNotebooks(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	folders, err := h.loadFolders(r.Context(), user.ID)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	data := notebooksData{Tree: buildTree(folders)}

	// Folder-share status for each root notebook (only roots can be shared).
	for _, root := range data.Tree {
		fv := folderShareView{JopID: root.JopID, Title: root.Title}
		info, err := h.shares.ShareInfoByJopID(r.Context(), user, root.JopID)
		if err != nil {
			h.serverError(w, r, err)
			return
		}
		fv.Share = info.FolderShare
		fv.Recipients = info.Recipients
		data.FolderShares = append(data.FolderShares, fv)
	}
	// Incoming folder-share invitations addressed to this user.
	invs, err := h.shares.IncomingInvitations(r.Context(), user)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	data.Invitations = invs
	for _, inv := range invs {
		if inv.ShareUser.Status == model.ShareWaiting {
			data.HasPendingInvites = true
			break
		}
	}
	data.SharingOpen = r.URL.Query().Get("sharing") == "1"

	if sel := r.URL.Query().Get("folder"); sel != "" {
		for _, f := range folders {
			if f.JopID == sel {
				data.SelectedID = f.JopID
				data.SelectedTitle = f.Title
				break
			}
		}
		if data.SelectedID != "" {
			notes, err := h.notesInFolder(r.Context(), user.ID, data.SelectedID)
			if err != nil {
				h.serverError(w, r, err)
				return
			}
			data.Notes = notes
		}
	}
	sidebar := &sidebarData{Tree: data.Tree, SelectedID: data.SelectedID}
	h.renderWithSidebar(w, r, http.StatusOK, "notebooks.html", "Notebooks", user, sess, sidebar, data)
}

type noteViewData struct {
	JopID     string
	Title     string
	FolderID  string
	Encrypted bool
	Body      template.HTML
	// Sharing status (deliverable 3 & 5).
	Share            *shareView // non-nil when this note is published
	FolderShared     bool       // the note's parent notebook is shared
	FolderRecipients int        // number of recipients on that folder share
	// ShareOpen reopens the sharing <details> panel right after a publish or
	// unpublish redirects back here (see shares.go's ?sharing=1 query).
	ShareOpen bool
}

func (h *Handler) handleNoteView(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	jopID := r.PathValue("jopID")
	it, err := h.st.Read().ItemByJopID(r.Context(), user.ID, jopID)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	if it == nil || it.JopType != model.JopNote {
		h.notFound(w, r, "Note not found.")
		return
	}
	data := noteViewData{JopID: jopID, FolderID: it.JopParentID, Encrypted: it.JopEncryptionApplied,
		ShareOpen: r.URL.Query().Get("sharing") == "1"}

	// Publish status for this note.
	if info, err := h.shares.ShareInfoByJopID(r.Context(), user, jopID); err != nil {
		h.serverError(w, r, err)
		return
	} else {
		data.Share = h.newShareView(info.NoteShare)
	}
	// Shared-with-users status inherited from the (root) parent notebook.
	if it.JopParentID != "" {
		if pinfo, err := h.shares.ShareInfoByJopID(r.Context(), user, it.JopParentID); err != nil {
			h.serverError(w, r, err)
			return
		} else if pinfo.FolderShare != nil {
			data.FolderShared = true
			data.FolderRecipients = len(pinfo.Recipients)
		}
	}

	sidebar := h.sidebarFor(r.Context(), user.ID, it.JopParentID)
	if it.JopEncryptionApplied {
		h.renderWithSidebar(w, r, http.StatusOK, "note.html", "Note", user, sess, sidebar, data)
		return
	}
	doc, err := serial.ParseDoc(it.Content)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	data.Title = doc.Title
	data.Body = h.renderMarkdown(doc.Body)
	h.renderWithSidebar(w, r, http.StatusOK, "note.html", data.Title, user, sess, sidebar, data)
}

type noteEditData struct {
	JopID    string
	Title    string
	Body     string
	FolderID string
}

func (h *Handler) handleNoteEdit(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	jopID := r.PathValue("jopID")
	it, err := h.st.Read().ItemByJopID(r.Context(), user.ID, jopID)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	if it == nil || it.JopType != model.JopNote {
		h.notFound(w, r, "Note not found.")
		return
	}
	if it.JopEncryptionApplied {
		h.forbidden(w, r, "This note is end-to-end encrypted; view or edit it in a Joplin app.")
		return
	}
	doc, err := serial.ParseDoc(it.Content)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	sidebar := h.sidebarFor(r.Context(), user.ID, it.JopParentID)
	h.renderWithSidebar(w, r, http.StatusOK, "note_edit.html", "Edit note", user, sess, sidebar,
		noteEditData{JopID: jopID, Title: doc.Title, Body: doc.Body, FolderID: it.JopParentID})
}

func (h *Handler) handleNoteSave(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	jopID := r.PathValue("jopID")
	it, err := h.st.Read().ItemByJopID(r.Context(), user.ID, jopID)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	if it == nil || it.JopType != model.JopNote {
		h.notFound(w, r, "Note not found.")
		return
	}
	if it.JopEncryptionApplied {
		h.forbidden(w, r, "This note is end-to-end encrypted; view or edit it in a Joplin app.")
		return
	}
	doc, err := serial.ParseDoc(it.Content)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	doc.HasTitle = true
	doc.Title = r.PostFormValue("title")
	doc.Body = normalizeBody(r.PostFormValue("body"))
	doc.SetProp("updated_time", serial.FormatTime(h.now()))

	if _, err := h.items.Save(r.Context(), user, jopID+".md", doc.Bytes(), ""); err != nil {
		h.saveError(w, r, err)
		return
	}
	http.Redirect(w, r, "/notes/"+jopID, http.StatusSeeOther)
}

func (h *Handler) handleNoteCreate(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	folderID := r.PostFormValue("folder")
	folder, err := h.st.Read().ItemByJopID(r.Context(), user.ID, folderID)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	if folder == nil || folder.JopType != model.JopFolder {
		h.forbidden(w, r, "Select an existing notebook for the note.")
		return
	}
	id := model.NewID()
	doc := buildNoteDoc(id, folderID, r.PostFormValue("title"), normalizeBody(r.PostFormValue("body")), h.now())
	if _, err := h.items.Save(r.Context(), user, id+".md", doc.Bytes(), ""); err != nil {
		h.saveError(w, r, err)
		return
	}
	http.Redirect(w, r, "/notes/"+id, http.StatusSeeOther)
}

func (h *Handler) handleNoteDelete(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	jopID := r.PathValue("jopID")
	it, err := h.st.Read().ItemByJopID(r.Context(), user.ID, jopID)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	folderID := ""
	if it != nil {
		folderID = it.JopParentID
	}
	if err := h.items.Delete(r.Context(), user.ID, jopID+".md"); err != nil {
		h.serverError(w, r, err)
		return
	}
	dest := "/notebooks"
	if folderID != "" {
		dest += "?folder=" + folderID
	}
	http.Redirect(w, r, dest, http.StatusSeeOther)
}

func (h *Handler) handleNotebookCreate(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	title := strings.TrimSpace(r.PostFormValue("title"))
	if title == "" {
		h.forbidden(w, r, "Notebook name is required.")
		return
	}
	id := model.NewID()
	// parent is optional (empty => top-level notebook).
	parent := r.PostFormValue("parent")
	doc := buildFolderDoc(id, parent, title, h.now())
	if _, err := h.items.Save(r.Context(), user, id+".md", doc.Bytes(), ""); err != nil {
		h.saveError(w, r, err)
		return
	}
	http.Redirect(w, r, "/notebooks?folder="+id, http.StatusSeeOther)
}

// normalizeBody strips CRLF that browsers submit so bodies stay LF-only,
// matching how the serial package round-trips content.
func normalizeBody(s string) string {
	return strings.ReplaceAll(s, "\r\n", "\n")
}

// saveError maps a service.Items write failure to a user-facing page.
//
// Only recognized domain errors have their text shown. Anything else is a
// driver- or infrastructure-level failure whose message can carry SQL text,
// table and column names, or the on-disk database path — none of which should
// reach a client — so it falls through to the generic 500 path, which logs the
// detail server-side instead.
func (h *Handler) saveError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, service.ErrMalformed):
		h.renderError(w, r, http.StatusBadRequest, "That note could not be saved: its content is not valid.")
	case errors.Is(err, service.ErrTooLarge):
		h.renderError(w, r, http.StatusRequestEntityTooLarge, "That note is too large to save.")
	case errors.Is(err, service.ErrQuotaExceeded):
		h.renderError(w, r, http.StatusRequestEntityTooLarge, "Saving this would exceed your storage quota.")
	case errors.Is(err, service.ErrReadOnlyItem):
		h.renderError(w, r, http.StatusForbidden, "You have read-only access to this item.")
	case errors.Is(err, service.ErrConflict):
		h.renderError(w, r, http.StatusConflict, "This note changed while you were editing it. Reload and try again.")
	case errors.Is(err, service.ErrNotFound):
		h.renderError(w, r, http.StatusNotFound, "That item could not be found.")
	case errors.Is(err, service.ErrForbidden):
		h.renderError(w, r, http.StatusForbidden, "You are not permitted to do that.")
	default:
		h.serverError(w, r, err)
	}
}
