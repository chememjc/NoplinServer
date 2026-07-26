package web

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"
	"time"

	"curtisanalytical.com/noplin/internal/audit"
	"curtisanalytical.com/noplin/internal/jex"
	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/serial"
)

// folderJopIDRe validates a notebook id submitted to the export form.
var folderJopIDRe = regexp.MustCompile(`^[0-9a-f]{32}$`)

// exportItemNameRe is the strict allowlist for the /export/item endpoint: a
// serialized item ("<32hex>.md"), a resource blob (".resource/<32hex>") or
// exactly "info.json". Anything else is refused before touching the store.
var exportItemNameRe = regexp.MustCompile(`^(?:[0-9a-f]{32}\.md|\.resource/[0-9a-f]{32}|info\.json)$`)

// slugRe strips any character outside [A-Za-z0-9._-] from a folder title so it
// is safe to place in a Content-Disposition filename.
var slugRe = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// exportFolderOption is one notebook the user owns, offered in the per-notebook
// scope selector.
type exportFolderOption struct {
	JopID string
	Title string
}

// exportFormData drives export.html: the pre-flight item counts per scope and
// the owned-notebook list.
type exportFormData struct {
	OwnedCount      int
	OwnedEncrypted  int
	SharedCount     int
	SharedEncrypted int
	Folders         []exportFolderOption
}

// preflight walks the account's item metas once to compute the export
// pre-flight: per-scope item and encrypted counts plus the owned-notebook list.
func (h *Handler) preflight(r *http.Request, userID string) (exportFormData, error) {
	var data exportFormData
	metas, err := h.st.Read().ListItemMetas(r.Context(), userID)
	if err != nil {
		return data, err
	}
	for i := range metas {
		m := &metas[i]
		if m.JopType <= 0 {
			continue // raw blob, not a serialized item
		}
		owned := m.UserID == userID
		if owned {
			data.OwnedCount++
			if m.JopEncryptionApplied {
				data.OwnedEncrypted++
			}
		} else {
			data.SharedCount++
			if m.JopEncryptionApplied {
				data.SharedEncrypted++
			}
		}
		if owned && m.JopType == model.JopFolder {
			title := m.JopID
			if it, err := h.st.Read().ItemByName(r.Context(), userID, m.Name); err == nil && it != nil {
				if doc, derr := serial.ParseDoc(it.Content); derr == nil && doc.Title != "" {
					title = doc.Title
				}
			}
			data.Folders = append(data.Folders, exportFolderOption{JopID: m.JopID, Title: title})
		}
	}
	return data, nil
}

func (h *Handler) handleExportForm(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	if !h.featureEnabled("web_jex_export") {
		h.notFound(w, r, "JEX export is disabled.")
		return
	}
	data, err := h.preflight(r, user.ID)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	h.render(w, r, http.StatusOK, "export.html", "Export", user, sess, data)
}

// acquireExport marks userID as having an export in flight, returning false if
// one already is. releaseExport clears it.
func (h *Handler) acquireExport(userID string) bool {
	h.exportMu.Lock()
	defer h.exportMu.Unlock()
	if h.exporting[userID] {
		return false
	}
	h.exporting[userID] = true
	return true
}

func (h *Handler) releaseExport(userID string) {
	h.exportMu.Lock()
	delete(h.exporting, userID)
	h.exportMu.Unlock()
}

// scopeMetas resolves the export scope to the item metas to stream. It returns
// (metas, ok): ok=false means the folder id was invalid/not a visible notebook
// (the caller answers 400). All reads are access-scoped to userID.
func (h *Handler) scopeMetas(r *http.Request, userID, scope, folder string) ([]model.Item, bool, error) {
	q := h.st.Read()
	switch scope {
	case "mine":
		m, err := jex.OwnedMetas(r.Context(), q, userID)
		return m, true, err
	case "shared":
		m, err := jex.SharedMetas(r.Context(), q, userID)
		return m, true, err
	case "notebook":
		if !folderJopIDRe.MatchString(folder) {
			return nil, false, nil
		}
		it, err := q.ItemByJopID(r.Context(), userID, folder)
		if err != nil {
			return nil, false, err
		}
		if it == nil || it.JopType != model.JopFolder {
			return nil, false, nil
		}
		m, err := jex.SubtreeMetas(r.Context(), q, userID, folder)
		return m, true, err
	default:
		return nil, false, nil
	}
}

func (h *Handler) handleExport(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	if !h.featureEnabled("web_jex_export") {
		h.notFound(w, r, "JEX export is disabled.")
		return
	}
	scope := r.PostFormValue("scope")
	folder := r.PostFormValue("folder")

	metas, ok, err := h.scopeMetas(r, user.ID, scope, folder)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	if !ok {
		h.renderError(w, r, http.StatusBadRequest, "Choose a valid export scope and notebook.")
		return
	}

	// One export per user at a time: a second concurrent request is bounced.
	if !h.acquireExport(user.ID) {
		h.setFlash(w, "An export is already running. Please wait for it to finish.")
		http.Redirect(w, r, "/export", http.StatusSeeOther)
		return
	}
	defer h.releaseExport(user.ID)

	// Headers must be set before the first body write; a mid-stream failure can
	// no longer change the status.
	slug := ""
	if scope == "notebook" {
		slug = h.folderSlug(r, user.ID, folder)
	}
	filename := exportFilename(scope, slug, time.UnixMilli(h.now()).UTC())
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="`+filename+`"`)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")

	stats, err := jex.ExportItems(r.Context(), h.st.Read(), user.ID, metas, h.streamWriter(w), true)
	if err != nil {
		// The response is already committed; we can only log and stop.
		h.log.Error("web: jex export stream failed", "user", user.ID, "scope", scope, "err", err)
		return
	}

	detail := scope
	if scope == "notebook" {
		detail = "notebook " + folder
	}
	detail += ": " + strconv.Itoa(len(metas)) + " items, " +
		strconv.Itoa(stats.EncryptedSkipped) + " encrypted skipped, " +
		strconv.Itoa(len(stats.Warnings)) + " warnings"
	h.audit.Record(r.Context(), user, "", audit.JEXExport, scope, detail, h.clientIP(r))
}

// exportFilename builds "noplin-<scope>[-<slug>]-YYYYMMDD.jex". slug is the
// pre-sanitized notebook slug (empty for non-notebook scopes).
func exportFilename(scope, slug string, now time.Time) string {
	name := "noplin-" + scope
	if scope == "notebook" {
		if slug == "" {
			slug = "export"
		}
		name += "-" + slug
	}
	return name + "-" + now.Format("20060102") + ".jex"
}

// folderSlug returns a filename-safe slug for the notebook, derived from its
// title sanitized to [A-Za-z0-9._-] and capped at 40 chars, falling back to
// "export" when the title yields nothing usable.
func (h *Handler) folderSlug(r *http.Request, userID, folder string) string {
	title := ""
	if it, err := h.st.Read().ItemByJopID(r.Context(), userID, folder); err == nil && it != nil {
		if doc, derr := serial.ParseDoc(it.Content); derr == nil {
			title = doc.Title
		}
	}
	slug := slugRe.ReplaceAllString(title, "")
	if len(slug) > 40 {
		slug = slug[:40]
	}
	if slug == "" {
		return "export"
	}
	return slug
}

// manifestItem is one entry the browser-side export needs to fetch and (when
// encrypted) decrypt an item or resource blob.
type manifestItem struct {
	Name        string `json:"name"`
	JopID       string `json:"jop_id"`
	JopType     int    `json:"jop_type"`
	Encrypted   bool   `json:"encrypted"`
	Size        int64  `json:"size"`
	UpdatedTime int64  `json:"updated_time"`
}

type exportManifest struct {
	Items             []manifestItem  `json:"items"`
	ActiveMasterKeyID string          `json:"activeMasterKeyId"`
	MasterKeys        []e2eeMasterKey `json:"masterKeys"`
}

func (h *Handler) handleExportManifest(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	if !h.featureEnabled("web_jex_export") {
		h.notFound(w, r, "JEX export is disabled.")
		return
	}
	// The subtree/scope resolution can be expensive; share the one-export-per-
	// user guard so concurrent manifest requests cannot multiply that work.
	if !h.acquireExport(user.ID) {
		http.Error(w, "an export is already running", http.StatusTooManyRequests)
		return
	}
	defer h.releaseExport(user.ID)

	scope := r.URL.Query().Get("scope")
	folder := r.URL.Query().Get("folder")
	metas, ok, err := h.scopeMetas(r, user.ID, scope, folder)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	if !ok {
		http.Error(w, "invalid scope or notebook", http.StatusBadRequest)
		return
	}

	out := exportManifest{Items: []manifestItem{}}
	for i := range metas {
		m := &metas[i]
		if m.JopType <= 0 {
			continue
		}
		out.Items = append(out.Items, manifestItem{
			Name: m.Name, JopID: m.JopID, JopType: m.JopType,
			Encrypted: m.JopEncryptionApplied, Size: m.ContentSize, UpdatedTime: m.UpdatedTime,
		})
		if m.JopType == model.JopResource {
			blobName := ".resource/" + m.JopID
			if blob, berr := h.st.Read().ItemMetaByName(r.Context(), user.ID, blobName); berr == nil && blob != nil {
				out.Items = append(out.Items, manifestItem{
					Name: blob.Name, JopID: blob.JopID, JopType: blob.JopType,
					Encrypted: blob.JopEncryptionApplied, Size: blob.ContentSize, UpdatedTime: blob.UpdatedTime,
				})
			}
		}
	}

	mks, active, err := h.loadMasterKeys(r, user.ID)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	out.MasterKeys = mks
	out.ActiveMasterKeyID = active
	if out.MasterKeys == nil {
		out.MasterKeys = []e2eeMasterKey{}
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(out)
}

func (h *Handler) handleExportItem(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	if !h.featureEnabled("web_jex_export") {
		h.notFound(w, r, "JEX export is disabled.")
		return
	}
	name := r.URL.Query().Get("name")
	if !exportItemNameRe.MatchString(name) {
		http.Error(w, "invalid item name", http.StatusBadRequest)
		return
	}
	it, err := h.st.Read().ItemByName(r.Context(), user.ID, name)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	if it == nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(it.Content)
}
