package web

import (
	"context"
	"encoding/json"
	"errors"
	"html/template"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"curtisanalytical.com/noplin/internal/audit"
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
	// Owned is true when this folder row belongs to the viewing user (a
	// non-owned row is an incoming folder-share grant).
	Owned bool
	// ReadOnly marks a non-owned folder reached through a share the viewer
	// cannot write to. ShowRO renders the "(RO)" badge — set only on the
	// share's root so the badge isn't repeated on every descendant.
	ReadOnly bool
	ShowRO   bool
	// Open pre-expands this node's <details> server-side (the chain from a
	// selected folder up to its root).
	Open    bool
	ShareID string
	// Notes is this folder's note list when it was rendered server-side;
	// NotesLoaded distinguishes "loaded and empty" from "not loaded yet"
	// (the sidebar JS lazy-loads the latter).
	Notes       []noteRef
	NotesLoaded bool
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
		nodes = append(nodes, &folderNode{JopID: m.JopID, Title: title, ParentID: m.JopParentID,
			Owned: m.UserID == userID, ShareID: m.JopShareID})
	}
	sort.Slice(nodes, func(i, j int) bool {
		return strings.ToLower(nodes[i].Title) < strings.ToLower(nodes[j].Title)
	})
	return nodes, nil
}

// buildTree assembles a parent/child forest from flat folder nodes. Folders
// whose parent is missing (or empty) become roots. The byID index covers
// every node, roots and descendants alike.
func buildTree(nodes []*folderNode) (roots []*folderNode, byID map[string]*folderNode) {
	byID = make(map[string]*folderNode, len(nodes))
	for _, n := range nodes {
		byID[n.JopID] = n
	}
	for _, n := range nodes {
		if parent, ok := byID[n.ParentID]; ok && n.ParentID != "" {
			parent.Children = append(parent.Children, n)
		} else {
			roots = append(roots, n)
		}
	}
	return roots, byID
}

// readOnlyShares maps share id -> read-only for every folder share the user
// has accepted. One ShareUsersByUser query; deliberately not the heavier
// service.Shares.IncomingInvitations (which does per-row folder lookups).
func (h *Handler) readOnlyShares(ctx context.Context, userID string) (map[string]bool, error) {
	sus, err := h.st.Read().ShareUsersByUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	ro := make(map[string]bool, len(sus))
	for _, su := range sus {
		if su.Status == model.ShareAccepted {
			ro[su.ShareID] = !su.CanWrite
		}
	}
	return ro, nil
}

// buildSidebarTree loads the viewer's folder forest and annotates share
// state: non-owned folders reached via a read-only share get ReadOnly, and
// their roots get the visible "(RO)" badge.
func (h *Handler) buildSidebarTree(ctx context.Context, userID string) ([]*folderNode, map[string]*folderNode, error) {
	folders, err := h.loadFolders(ctx, userID)
	if err != nil {
		return nil, nil, err
	}
	roots, byID := buildTree(folders)
	roMap, err := h.readOnlyShares(ctx, userID)
	if err != nil {
		return nil, nil, err
	}
	for _, n := range folders {
		n.ReadOnly = !n.Owned && n.ShareID != "" && roMap[n.ShareID]
	}
	for _, r := range roots {
		if !r.Owned && r.ReadOnly {
			r.ShowRO = true
		}
	}
	return roots, byID, nil
}

// markOpenChain pre-expands the selected folder and every ancestor so the
// server-rendered tree already shows the current location. The visited set
// guards against parent cycles (buildTree does not reject them).
func markOpenChain(byID map[string]*folderNode, selected string) {
	visited := make(map[string]bool)
	for n := byID[selected]; n != nil && !visited[n.JopID]; n = byID[n.ParentID] {
		visited[n.JopID] = true
		n.Open = true
	}
}

// notesInFolder lists notes whose parent is folderJopID, with titles.
func (h *Handler) notesInFolder(ctx context.Context, userID, folderJopID string) ([]noteRef, error) {
	metas, err := h.st.Read().ItemMetasByJopParent(ctx, userID, folderJopID)
	if err != nil {
		return nil, err
	}
	var refs []noteRef
	for i := range metas {
		m := &metas[i]
		if m.JopType != model.JopNote {
			continue // the parent query also returns sub-folders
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

// handleNotebookNotes (GET /notebooks/{jopID}/notes) returns one notebook's
// note list as JSON for the sidebar tree's lazy expansion. Identity comes
// only from the session (h.authed); the folder lookup is access-scoped by
// user.ID, and a folder the caller cannot access answers exactly like one
// that does not exist.
func (h *Handler) handleNotebookNotes(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	jopID := r.PathValue("jopID")
	it, err := h.st.Read().ItemByJopID(r.Context(), user.ID, jopID)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	if it == nil || it.JopType != model.JopFolder {
		http.NotFound(w, r)
		return
	}
	notes, err := h.notesInFolder(r.Context(), user.ID, jopID)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	type noteJSON struct {
		ID        string `json:"id"`
		Title     string `json:"title"`
		Published bool   `json:"published"`
	}
	// Non-nil slice: an empty folder serializes as [], never null.
	out := make([]noteJSON, 0, len(notes))
	for _, n := range notes {
		out = append(out, noteJSON{ID: n.JopID, Title: n.Title, Published: n.Published})
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{"notes": out})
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
	// SelectedOwned is true when the selected notebook belongs to the viewer
	// (not an incoming folder-share grant). Controls the delete-notebook UI.
	SelectedOwned bool
	// NoteCount is len(Notes); used in the delete confirmation copy.
	NoteCount int
	// Sharing (deliverable 4).
	FolderShares []folderShareView
	Invitations  []service.InvitationView
	// SharingOpen reopens the sharing/invitations <details> panels right after
	// a share mutation redirects back here (see shares.go's ?sharing=1 query).
	SharingOpen bool
	// HasPendingInvites forces the invitations panel open even without
	// ?sharing=1: a pending invitation must never hide behind a closed panel.
	HasPendingInvites bool
	// Virtual, when set, replaces the folder listing with a phantom-notebook
	// listing (?virtual=shared-with-me|shared-by-me|published).
	Virtual *virtualPageData
}

// virtualNode is one phantom (virtual) notebook entry in the sidebar:
// a web-UI-only construct with no DB row and no jop id, shown only while
// its count is non-zero.
type virtualNode struct {
	Slug  string
	Title string
	Count int64
}

// virtualPageDefs is the closed set of phantom-notebook pages, in sidebar
// order. Any ?virtual= slug outside this set falls back to the plain
// notebooks page.
var virtualPageDefs = []struct{ Slug, Title string }{
	{"shared-with-me", "Shared with me"},
	{"shared-by-me", "Shared with others"},
	{"published", "Published notes"},
}

// virtualTitle resolves a phantom-page slug to its display title.
func virtualTitle(slug string) (string, bool) {
	for _, d := range virtualPageDefs {
		if d.Slug == slug {
			return d.Title, true
		}
	}
	return "", false
}

// virtualNodesFor runs the three phantom-notebook COUNT queries for the
// viewer and returns a node per non-zero count, in fixed order. Fail-soft
// like the rest of the sidebar: a failed count logs and omits its node.
func (h *Handler) virtualNodesFor(ctx context.Context, userID string) []virtualNode {
	q := h.st.Read()
	counts := []func(context.Context, string) (int64, error){
		q.CountNoteSharesToViewer, q.CountNoteSharesByOwner, q.CountPublishedSharesByOwner,
	}
	var nodes []virtualNode
	for i, d := range virtualPageDefs {
		n, err := counts[i](ctx, userID)
		if err != nil {
			h.log.Error("web: sidebar virtual count failed", "userID", userID, "slug", d.Slug, "err", err)
			continue
		}
		if n > 0 {
			nodes = append(nodes, virtualNode{Slug: d.Slug, Title: d.Title, Count: n})
		}
	}
	return nodes
}

// sidebarData drives the persistent notebooks sidebar rendered by
// templates/foldertree.html's "sidebar" block on every note-centric page.
type sidebarData struct {
	Tree           []*folderNode
	SelectedID     string
	SelectedNoteID string
	// Virtual lists the phantom notebooks (shared with me / with others /
	// published) that currently have content; SelectedVirtual highlights the
	// active one on /notebooks?virtual= pages.
	Virtual         []virtualNode
	SelectedVirtual string
}

// sidebarFor loads the folder tree for the sidebar, pre-expands the chain to
// the selected folder and pre-renders that folder's notes (every other
// folder's notes load lazily via GET /notebooks/{jopID}/notes). On error it
// logs and returns nil so the page still renders (without a sidebar) instead
// of 500ing.
func (h *Handler) sidebarFor(ctx context.Context, userID, selectedFolder, selectedNote string) *sidebarData {
	roots, byID, err := h.buildSidebarTree(ctx, userID)
	if err != nil {
		h.log.Error("web: sidebar folder load failed", "userID", userID, "err", err)
		return nil
	}
	markOpenChain(byID, selectedFolder)
	if n := byID[selectedFolder]; n != nil {
		notes, err := h.notesInFolder(ctx, userID, selectedFolder)
		if err != nil {
			// Leave the folder unloaded: the sidebar JS can retry lazily.
			h.log.Error("web: sidebar notes load failed", "userID", userID, "folder", selectedFolder, "err", err)
		} else {
			n.Notes, n.NotesLoaded = notes, true
		}
	}
	return &sidebarData{Tree: roots, SelectedID: selectedFolder, SelectedNoteID: selectedNote,
		Virtual: h.virtualNodesFor(ctx, userID)}
}

// virtualRow is one note row on a phantom-notebook page. NoteJopID and Title
// are always set; the remaining fields are per-slug extras.
type virtualRow struct {
	NoteJopID string
	Title     string
	// shared-with-me extras.
	OwnerEmail string
	CanWrite   bool
	// shared-by-me + published extras. ShareID drives the row's action forms
	// (suspend/unshare/unpublish); Suspended drives the pause/resume toggle.
	ShareID   string
	Suspended bool
	// shared-by-me extra.
	RecipientCount int
	// published extras.
	PublicURL         string
	HasExpiry         bool
	ExpiresLabel      string
	Expired           bool
	PasswordProtected bool
	// PasswordAvailable: stored recoverably, so a reveal link is offered.
	// False for legacy hash-only links (published from a sync client).
	PasswordAvailable bool
	// RevealedPassword is non-empty only for the single row the owner is
	// currently revealing (?reveal=<shareID>); never populated otherwise.
	RevealedPassword string
}

// virtualPageData is the main-pane listing for one phantom notebook.
type virtualPageData struct {
	Slug  string
	Title string
	Rows  []virtualRow
	// Back is the same-site return target the row action forms post, so the
	// user lands back on this listing (with the sharing panel marker).
	Back string
}

// noteTitle loads a note's title under ownerID's scope. ok=false when the
// item cannot be loaded or parsed — phantom listings skip such rows.
func (h *Handler) noteTitle(ctx context.Context, ownerID, jopID string) (title string, ok bool) {
	it, err := h.st.Read().ItemByJopID(ctx, ownerID, jopID)
	if err != nil || it == nil {
		return "", false
	}
	doc, err := serial.ParseDoc(it.Content)
	if err != nil {
		return "", false
	}
	return doc.Title, true
}

// virtualPage builds the full listing for one phantom-notebook page. Only the
// active page pays for its list (the sidebar shows counts only). Titles are
// resolved per row via ItemByJopID + ParseDoc — a bounded N+1, same pattern
// as notesInFolder; rows whose note fails to load are skipped.
func (h *Handler) virtualPage(ctx context.Context, user *model.User, slug, title, revealID string) (*virtualPageData, error) {
	vp := &virtualPageData{Slug: slug, Title: title, Back: "/notebooks?virtual=" + slug}
	q := h.st.Read()
	switch slug {
	case "shared-with-me":
		grants, err := q.NoteUserSharesForViewer(ctx, user.ID)
		if err != nil {
			return nil, err
		}
		for i := range grants {
			g := &grants[i]
			noteTitle, ok := h.noteTitle(ctx, g.Share.OwnerID, g.Share.NoteID)
			if !ok {
				continue
			}
			ownerEmail := ""
			if owner, err := q.UserByID(ctx, g.Share.OwnerID); err == nil && owner != nil {
				ownerEmail = owner.Email
			}
			vp.Rows = append(vp.Rows, virtualRow{NoteJopID: g.Share.NoteID, Title: noteTitle,
				OwnerEmail: ownerEmail, CanWrite: g.CanWrite})
		}
	case "shared-by-me":
		shares, err := q.NoteUserSharesByOwner(ctx, user.ID)
		if err != nil {
			return nil, err
		}
		for i := range shares {
			s := &shares[i]
			noteTitle, ok := h.noteTitle(ctx, user.ID, s.NoteID)
			if !ok {
				continue
			}
			count := 0
			if recips, err := h.shares.Recipients(ctx, user, s.ID); err == nil {
				count = len(recips)
			}
			vp.Rows = append(vp.Rows, virtualRow{NoteJopID: s.NoteID, Title: noteTitle,
				ShareID: s.ID, Suspended: s.Suspended, RecipientCount: count})
		}
	case "published":
		shares, err := q.PublishedSharesByOwner(ctx, user.ID)
		if err != nil {
			return nil, err
		}
		for i := range shares {
			s := &shares[i]
			noteTitle, ok := h.noteTitle(ctx, user.ID, s.NoteID)
			if !ok {
				continue
			}
			row := virtualRow{NoteJopID: s.NoteID, Title: noteTitle, ShareID: s.ID,
				Suspended: s.Suspended, PublicURL: h.publicURL(s.ID),
				PasswordProtected: s.PasswordHash != "", PasswordAvailable: s.PasswordPlain != ""}
			if s.ExpiresTime > 0 {
				row.HasExpiry = true
				row.ExpiresLabel = time.UnixMilli(s.ExpiresTime).UTC().Format("2006-01-02 15:04 UTC")
				row.Expired = h.now() > s.ExpiresTime
			}
			// Per-row reveal: revealID can only match a share already in this
			// owner-scoped list, so a forged id for someone else's link finds
			// no row and reveals nothing.
			if revealID != "" && s.ID == revealID && s.PasswordPlain != "" {
				pw, err := h.shares.RevealPassword(s.PasswordPlain)
				if err != nil {
					return nil, err
				}
				row.RevealedPassword = pw
			}
			vp.Rows = append(vp.Rows, row)
		}
	}
	sort.Slice(vp.Rows, func(i, j int) bool {
		return strings.ToLower(vp.Rows[i].Title) < strings.ToLower(vp.Rows[j].Title)
	})
	return vp, nil
}

func (h *Handler) handleNotebooks(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	tree, byID, err := h.buildSidebarTree(r.Context(), user.ID)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	data := notebooksData{Tree: tree}

	// Phantom-notebook pages. The slug is validated against the closed set;
	// any other value (a jop id, a path fragment, an empty string) simply
	// falls through to the plain notebooks page — no error, no leak.
	if slug := r.URL.Query().Get("virtual"); slug != "" {
		if title, ok := virtualTitle(slug); ok {
			vp, err := h.virtualPage(r.Context(), user, slug, title, r.URL.Query().Get("reveal"))
			if err != nil {
				h.serverError(w, r, err)
				return
			}
			data.Virtual = vp
			sidebar := &sidebarData{Tree: tree, Virtual: h.virtualNodesFor(r.Context(), user.ID),
				SelectedVirtual: slug}
			h.renderWithSidebar(w, r, http.StatusOK, "notebooks.html", title, user, sess, sidebar, data)
			return
		}
	}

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
		if f, ok := byID[sel]; ok {
			data.SelectedID = f.JopID
			data.SelectedTitle = f.Title
			data.SelectedOwned = f.Owned
		}
		if data.SelectedID != "" {
			notes, err := h.notesInFolder(r.Context(), user.ID, data.SelectedID)
			if err != nil {
				h.serverError(w, r, err)
				return
			}
			data.Notes = notes
			data.NoteCount = len(notes)
			// Reuse the fetched list for the sidebar's copy of this folder.
			node := byID[data.SelectedID]
			node.Notes, node.NotesLoaded = notes, true
		}
	}
	markOpenChain(byID, data.SelectedID)
	sidebar := &sidebarData{Tree: data.Tree, SelectedID: data.SelectedID,
		Virtual: h.virtualNodesFor(r.Context(), user.ID)}
	h.renderWithSidebar(w, r, http.StatusOK, "notebooks.html", "Notebooks", user, sess, sidebar, data)
}

// resolvedNote is the outcome of resolveNoteForViewer: the note item plus,
// when reached through a web-only note-user share, the granting share, the
// note's owner (the actor for writes) and the viewer's write capability.
type resolvedNote struct {
	Item         *model.Item
	Owner        *model.User
	ViaShare     *model.Share
	MembershipID string
	CanWrite     bool
}

// resolveNoteForViewer resolves a note for the web note pages: first the
// normal access-scoped path (user_items join — owner or folder-share
// recipient; behavior unchanged), then the note-user-share fallback. The
// fallback is the ONLY widening beyond user_items anywhere, and it is
// self-contained: an accepted type-100 membership naming this exact note,
// then the item loaded under the OWNER's scope — so the instant the owner
// loses or deletes the note, stale grants confer nothing. Encrypted notes
// never resolve through the fallback (the web cannot render them for a
// recipient). Returns (nil, nil) for "not found / not yours".
func (h *Handler) resolveNoteForViewer(ctx context.Context, viewer *model.User, jopID string) (*resolvedNote, error) {
	it, err := h.st.Read().ItemByJopID(ctx, viewer.ID, jopID)
	if err != nil {
		return nil, err
	}
	if it != nil {
		if it.JopType != model.JopNote {
			return nil, nil
		}
		return &resolvedNote{Item: it}, nil
	}
	share, su, err := h.shares.NoteShareForViewer(ctx, viewer.ID, jopID)
	if err != nil || share == nil {
		return nil, err
	}
	it, err = h.st.Read().ItemByJopID(ctx, share.OwnerID, share.NoteID)
	if err != nil {
		return nil, err
	}
	if it == nil || it.JopType != model.JopNote || it.JopEncryptionApplied {
		return nil, nil
	}
	owner, err := h.st.Read().UserByID(ctx, share.OwnerID)
	if err != nil {
		return nil, err
	}
	if owner == nil {
		return nil, nil
	}
	return &resolvedNote{Item: it, Owner: owner, ViaShare: share, MembershipID: su.ID, CanWrite: su.CanWrite}, nil
}

type noteViewData struct {
	JopID     string
	Title     string
	FolderID  string
	Encrypted bool
	Body      template.HTML
	// Sharing status (deliverable 3 & 5).
	Share *shareView // non-nil when the VIEWER published this note
	// OtherShares are publish links other users created over this note (the
	// note's owner sees recipient-created links here and can remove them).
	OtherShares []otherShareView
	// CanPublish: the publish form renders (owner always; an accepted
	// folder-share recipient when the share allows recipient publishing).
	CanPublish bool
	// OwnedByViewer: the viewer owns this note (not merely a recipient
	// publisher). Only the owner may enable anonymous editing.
	OwnedByViewer    bool
	FolderShared     bool // the note's parent notebook is shared
	FolderRecipients int  // number of recipients on that folder share
	// SharedView: the viewer reaches this note only through a note-user
	// share; owner-only panels are hidden and editing follows SharedCanWrite.
	SharedView         bool
	SharedOwnerEmail   string
	SharedCanWrite     bool
	SharedMembershipID string // for the recipient's "remove me" control
	// NoteUserRecipients lists who this (owned) note is directly shared with.
	NoteUserRecipients []service.ShareUserView
	// ShareOpen reopens the sharing <details> panel right after a publish or
	// unpublish redirects back here (see shares.go's ?sharing=1 query).
	ShareOpen bool
	// MoveFolders lists writable notebooks the note can be moved into (note
	// view only; empty when the viewer cannot move this note).
	MoveFolders []exportFolderOption
}

func (h *Handler) handleNoteView(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	jopID := r.PathValue("jopID")
	rn, err := h.resolveNoteForViewer(r.Context(), user, jopID)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	if rn == nil {
		h.notFound(w, r, "Note not found.")
		return
	}
	it := rn.Item
	data := noteViewData{JopID: jopID, FolderID: it.JopParentID, Encrypted: it.JopEncryptionApplied,
		ShareOpen: r.URL.Query().Get("sharing") == "1"}

	// A note reached only through a note-user share: render it with the
	// shared-view chrome and none of the owner-only panels, then stop — the
	// publish/share status lookups below are all owner-scoped.
	if rn.ViaShare != nil {
		data.SharedView = true
		data.SharedOwnerEmail = rn.Owner.Email
		data.SharedCanWrite = rn.CanWrite
		data.SharedMembershipID = rn.MembershipID
		data.FolderID = "" // the owner's folder means nothing in this sidebar
		doc, err := serial.ParseDoc(it.Content)
		if err != nil {
			h.serverError(w, r, err)
			return
		}
		data.Title = doc.Title
		data.Body = h.renderMarkdownWithResources(doc.Body, func(id string) string { return "/resources/" + id })
		sidebar := h.sidebarFor(r.Context(), user.ID, "", "")
		h.renderWithSidebar(w, r, http.StatusOK, "note.html", data.Title, user, sess, sidebar, data)
		return
	}

	// Publish status for this note.
	if info, err := h.shares.ShareInfoByJopID(r.Context(), user, jopID); err != nil {
		h.serverError(w, r, err)
		return
	} else {
		data.Share = h.newShareView(info.NoteShare)
		for i := range info.NoteShares {
			if info.NoteShares[i].Own {
				continue
			}
			data.OtherShares = append(data.OtherShares, otherShareView{
				View:           h.newShareView(&info.NoteShares[i].Share),
				PublisherEmail: info.NoteShares[i].PublisherEmail,
			})
		}
		// Owner-only password reveal: ShareByNote is viewer-scoped, so only
		// the publish creator ever gets a non-nil NoteShare here. A plain GET
		// is safe — no state changes, the page is no-store, and the global
		// Referrer-Policy keeps the ?reveal URL out of outbound Referers.
		if data.Share != nil && r.URL.Query().Get("reveal") == "1" {
			pw, err := h.shares.RevealPassword(info.NoteShare.PasswordPlain)
			if err != nil {
				h.serverError(w, r, err)
				return
			}
			data.Share.Password = pw
			data.ShareOpen = true
		}
		if data.Share != nil {
			if b, err := h.st.Read().ShareEditBackupGet(r.Context(), info.NoteShare.ID); err != nil {
				h.serverError(w, r, err)
				return
			} else {
				data.Share.HasBackup = b != nil
			}
		}
	}
	data.OwnedByViewer = it.UserID == user.ID
	if can, err := h.shares.MayPublish(r.Context(), user, jopID); err != nil {
		h.serverError(w, r, err)
		return
	} else {
		data.CanPublish = can
	}
	// Direct person-to-person shares of this (owned) note.
	if it.UserID == user.ID {
		if _, recips, err := h.shares.NoteUserShare(r.Context(), user, jopID); err != nil {
			h.serverError(w, r, err)
			return
		} else {
			data.NoteUserRecipients = recips
		}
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

	sidebar := h.sidebarFor(r.Context(), user.ID, it.JopParentID, jopID)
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
	// Resolve Joplin `:/<resourceId>` attachment links to the authed
	// access-scoped streaming route so embedded images render inline.
	data.Body = h.renderMarkdownWithResources(doc.Body, func(id string) string { return "/resources/" + id })
	// Move targets: owner-only, plaintext notes, other owned notebooks.
	if data.OwnedByViewer && !data.Encrypted {
		if folders, err := h.writableNotebookOptions(r.Context(), user.ID, data.FolderID); err == nil {
			data.MoveFolders = folders
		}
	}
	h.renderWithSidebar(w, r, http.StatusOK, "note.html", data.Title, user, sess, sidebar, data)
}

// writableNotebookOptions lists owned folders the user may move a note into,
// excluding excludeJopID (usually the note's current parent).
func (h *Handler) writableNotebookOptions(ctx context.Context, userID, excludeJopID string) ([]exportFolderOption, error) {
	metas, err := h.st.Read().ItemMetasByJopType(ctx, userID, model.JopFolder)
	if err != nil {
		return nil, err
	}
	var out []exportFolderOption
	for i := range metas {
		m := &metas[i]
		if m.UserID != userID {
			continue // shared-in folders: moving into them needs canWrite; restrict to owned for simplicity
		}
		if m.JopID == excludeJopID {
			continue
		}
		title := m.JopID
		if it, err := h.st.Read().ItemByName(ctx, userID, m.Name); err == nil && it != nil {
			if doc, derr := serial.ParseDoc(it.Content); derr == nil && doc.Title != "" {
				title = doc.Title
			}
		}
		out = append(out, exportFolderOption{JopID: m.JopID, Title: title})
	}
	sort.Slice(out, func(i, j int) bool {
		return strings.ToLower(out[i].Title) < strings.ToLower(out[j].Title)
	})
	return out, nil
}

type noteEditData struct {
	JopID    string
	Title    string
	Body     string
	FolderID string
}

func (h *Handler) handleNoteEdit(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	jopID := r.PathValue("jopID")
	rn, err := h.resolveNoteForViewer(r.Context(), user, jopID)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	// A read-only note-share grant gets the same 404 as no grant: the edit
	// surface simply does not exist for that viewer.
	if rn == nil || (rn.ViaShare != nil && !rn.CanWrite) {
		h.notFound(w, r, "Note not found.")
		return
	}
	it := rn.Item
	if it.JopEncryptionApplied {
		h.forbidden(w, r, "This note is end-to-end encrypted; view or edit it in a Joplin app.")
		return
	}
	doc, err := serial.ParseDoc(it.Content)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	folderID := it.JopParentID
	if rn.ViaShare != nil {
		folderID = ""
	}
	sidebar := h.sidebarFor(r.Context(), user.ID, folderID, jopID)
	h.renderWithSidebar(w, r, http.StatusOK, "note_edit.html", "Edit note", user, sess, sidebar,
		noteEditData{JopID: jopID, Title: doc.Title, Body: doc.Body, FolderID: folderID})
}

func (h *Handler) handleNoteSave(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	jopID := r.PathValue("jopID")
	rn, err := h.resolveNoteForViewer(r.Context(), user, jopID)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	if rn == nil || (rn.ViaShare != nil && !rn.CanWrite) {
		h.notFound(w, r, "Note not found.")
		return
	}
	it := rn.Item
	if it.JopEncryptionApplied {
		h.forbidden(w, r, "This note is end-to-end encrypted; view or edit it in a Joplin app.")
		return
	}
	doc, err := serial.ParseDoc(it.Content)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	newBody := normalizeBody(r.PostFormValue("body"))
	// A note-user-share recipient edits the OWNER's note but is not the owner:
	// like the anonymous-edit path, they must not be able to introduce a new
	// `:/id` resource reference, which would make an unrelated resource of the
	// owner fetchable through /resources/{id}'s reference check. Prose edits
	// are unrestricted; the owner's own edits (ViaShare == nil) are unaffected.
	if rn.ViaShare != nil && addsResourceRef(newBody, doc.Body) {
		h.forbidden(w, r, "You can edit the text of this shared note, but cannot add new attachments or images to it.")
		return
	}
	doc.HasTitle = true
	doc.Title = r.PostFormValue("title")
	doc.Body = newBody
	doc.SetProp("updated_time", serial.FormatTime(h.now()))

	// A note-share write is applied AS THE OWNER: the CanWrite check above is
	// the authorization (the grant carries no user_items row for canWriteItem
	// to see), the owner-actor save records change rows for the owner's
	// audience so the edit syncs normally, and quota is charged to the owner.
	actor := user
	if rn.ViaShare != nil {
		actor = rn.Owner
	}
	wantsJSON := strings.Contains(r.Header.Get("Accept"), "application/json")
	if _, err := h.items.Save(r.Context(), actor, jopID+".md", doc.Bytes(), ""); err != nil {
		if wantsJSON {
			h.saveErrorJSON(w, r, err)
		} else {
			h.saveError(w, r, err)
		}
		return
	}
	switch {
	case wantsJSON:
		// The editor's in-place "Save": the page stays put, so answer with a
		// verdict instead of a redirect.
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	case r.PostFormValue("stay") == "1":
		// No-JS fallback for the same button: back into the editor.
		h.setFlash(w, "Saved.")
		http.Redirect(w, r, "/notes/"+jopID+"/edit", http.StatusSeeOther)
	default:
		http.Redirect(w, r, "/notes/"+jopID, http.StatusSeeOther)
	}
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
	// A note born inside a shared subtree carries the share's stamp, exactly
	// as a desktop client would write it; Save's canCreateInShare gate turns
	// this into a 403 for read-only recipients.
	if folder.JopShareID != "" {
		doc.SetProp("share_id", folder.JopShareID)
		doc.SetProp("is_shared", "1")
	}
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

func (h *Handler) handleNoteMove(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	jopID := r.PathValue("jopID")
	targetFolder := strings.TrimSpace(r.PostFormValue("folder"))
	if targetFolder == "" {
		h.forbidden(w, r, "Select a destination notebook.")
		return
	}
	rn, err := h.resolveNoteForViewer(r.Context(), user, jopID)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	if rn == nil || rn.Item == nil || rn.Item.JopType != model.JopNote {
		h.notFound(w, r, "Note not found.")
		return
	}
	// Owner-only: folder-share and note-user recipients must not reparent the
	// owner's notes (that would unstamp shares or hide content from the owner).
	it := rn.Item
	if it.UserID != user.ID || rn.ViaShare != nil {
		h.forbidden(w, r, "Only the note owner can move this note.")
		return
	}
	if it.JopEncryptionApplied {
		h.forbidden(w, r, "Encrypted notes cannot be moved in the web UI.")
		return
	}
	folder, err := h.st.Read().ItemByJopID(r.Context(), user.ID, targetFolder)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	if folder == nil || folder.JopType != model.JopFolder {
		h.forbidden(w, r, "Select an existing notebook.")
		return
	}
	// Destination must be owned by the same user (not a shared-in folder).
	if folder.UserID != user.ID {
		h.forbidden(w, r, "You can only move notes into notebooks you own.")
		return
	}
	doc, err := serial.ParseDoc(it.Content)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	doc.SetProp("parent_id", targetFolder)
	// Match handleNoteCreate: stamp share when entering a shared subtree.
	if folder.JopShareID != "" {
		doc.SetProp("share_id", folder.JopShareID)
		doc.SetProp("is_shared", "1")
	} else {
		doc.SetProp("share_id", "")
		doc.SetProp("is_shared", "0")
	}
	doc.SetProp("updated_time", serial.FormatTime(h.now()))
	if _, err := h.items.Save(r.Context(), user, jopID+".md", doc.Bytes(), ""); err != nil {
		h.saveError(w, r, err)
		return
	}
	h.audit.Record(r.Context(), user, "", audit.NoteMove, jopID, "folder="+targetFolder, h.clientIP(r))
	http.Redirect(w, r, "/notes/"+jopID, http.StatusSeeOther)
}

func (h *Handler) handleNotebookDelete(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	jopID := r.PathValue("jopID")
	ad := h.accountData()
	title, err := ad.NotebookTitle(r.Context(), user.ID, jopID)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	confirm := strings.TrimSpace(r.PostFormValue("confirm"))
	// Typed confirm: exact notebook title (case-sensitive match of displayed
	// title) or the literal DELETE.
	if confirm != "DELETE" && confirm != title {
		h.setFlash(w, "Notebook not deleted: type the notebook name or DELETE to confirm.")
		http.Redirect(w, r, "/notebooks?folder="+jopID, http.StatusSeeOther)
		return
	}
	stats, err := ad.DeleteNotebookSubtree(r.Context(), user, jopID)
	if err != nil {
		if errors.Is(err, service.ErrNotFound) {
			h.notFound(w, r, "Notebook not found.")
			return
		}
		if errors.Is(err, service.ErrForbidden) {
			h.forbidden(w, r, "You can only delete notebooks you own.")
			return
		}
		h.serverError(w, r, err)
		return
	}
	detail := "folders=" + strconv.Itoa(stats.FoldersDeleted) +
		" notes=" + strconv.Itoa(stats.NotesDeleted) +
		" shares=" + strconv.Itoa(stats.SharesDeleted)
	h.audit.Record(r.Context(), user, "", audit.NotebookDelete, jopID, detail, h.clientIP(r))
	h.setFlash(w, "Notebook deleted ("+strconv.Itoa(stats.NotesDeleted)+" notes, "+strconv.Itoa(stats.FoldersDeleted)+" folders).")
	http.Redirect(w, r, "/notebooks", http.StatusSeeOther)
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
	parentShareID := ""
	if parent != "" {
		pf, err := h.st.Read().ItemByJopID(r.Context(), user.ID, parent)
		if err != nil {
			h.serverError(w, r, err)
			return
		}
		if pf == nil || pf.JopType != model.JopFolder {
			h.forbidden(w, r, "Select an existing notebook as the parent.")
			return
		}
		parentShareID = pf.JopShareID
	}
	doc := buildFolderDoc(id, parent, title, h.now())
	// Sub-notebooks created inside a shared subtree inherit its stamp (see
	// handleNoteCreate); read-only recipients get a 403 from Save.
	if parentShareID != "" {
		doc.SetProp("share_id", parentShareID)
		doc.SetProp("is_shared", "1")
	}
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
	status, msg, known := saveErrorStatus(err)
	if !known {
		h.serverError(w, r, err)
		return
	}
	h.renderError(w, r, status, msg)
}

// saveErrorJSON is saveError for the editor's fetch-based save: same mapping,
// JSON body instead of an error page.
func (h *Handler) saveErrorJSON(w http.ResponseWriter, r *http.Request, err error) {
	status, msg, known := saveErrorStatus(err)
	if !known {
		h.log.Error("web: server error", "path", r.URL.Path, "err", err)
		status, msg = http.StatusInternalServerError, "Something went wrong."
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "message": msg})
}

// saveErrorStatus maps a service.Items write failure to a status and message.
// known is false for anything but recognized domain errors: those messages
// can carry SQL text, table and column names, or the on-disk database path —
// none of which should reach a client — so callers log them and answer with
// a generic 500 instead.
func saveErrorStatus(err error) (status int, msg string, known bool) {
	switch {
	case errors.Is(err, service.ErrMalformed):
		return http.StatusBadRequest, "That note could not be saved: its content is not valid.", true
	case errors.Is(err, service.ErrTooLarge):
		return http.StatusRequestEntityTooLarge, "That note is too large to save.", true
	case errors.Is(err, service.ErrQuotaExceeded):
		return http.StatusRequestEntityTooLarge, "Saving this would exceed your storage quota.", true
	case errors.Is(err, service.ErrReadOnlyItem):
		return http.StatusForbidden, "You have read-only access to this item.", true
	case errors.Is(err, service.ErrConflict):
		return http.StatusConflict, "This note changed while you were editing it. Reload and try again.", true
	case errors.Is(err, service.ErrNotFound):
		return http.StatusNotFound, "That item could not be found.", true
	case errors.Is(err, service.ErrForbidden):
		return http.StatusForbidden, "You are not permitted to do that.", true
	default:
		return 0, "", false
	}
}
