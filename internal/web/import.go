package web

import (
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"

	"curtisanalytical.com/noplin/internal/audit"
	"curtisanalytical.com/noplin/internal/jex"
	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/service"
)

func (h *Handler) handleImportForm(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	if !h.featureEnabled("web_jex_import") {
		h.notFound(w, r, "JEX import is disabled.")
		return
	}
	h.render(w, r, http.StatusOK, "import.html", "Import", user, sess, importResult{Email: user.Email})
}

// importResult carries the post-import or post-wipe summary shown to the user.
type importResult struct {
	Done      bool
	Wiped     bool
	Mode      string
	Folders   int
	Notes     int
	Resources int
	Tags      int
	NoteTags  int
	Updated   int
	KeptLocal int
	Skipped   []string
	Error     string
	Email     string // for typed-confirm hints
}

func (h *Handler) accountData() *service.AccountData {
	return service.NewAccountData(h.st, h.items, h.shares)
}

// confirmMatchesEmail is the server-side typed confirmation for destructive
// account data ops. Comparison is case-insensitive on the email.
func confirmMatchesEmail(confirm, email string) bool {
	return strings.EqualFold(strings.TrimSpace(confirm), strings.TrimSpace(email))
}

func (h *Handler) handleImportWipe(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	if !h.featureEnabled("web_jex_import") {
		h.notFound(w, r, "JEX import is disabled.")
		return
	}
	res := importResult{Email: user.Email}
	if !confirmMatchesEmail(r.PostFormValue("confirm"), user.Email) {
		res.Error = "Type your account email exactly to confirm wiping all your notes and shares."
		h.render(w, r, http.StatusBadRequest, "import.html", "Import", user, sess, res)
		return
	}

	select {
	case h.importSem <- struct{}{}:
		defer func() { <-h.importSem }()
	default:
		res.Error = "Another import or wipe is already running. Please try again in a few minutes."
		h.render(w, r, http.StatusServiceUnavailable, "import.html", "Import", user, sess, res)
		return
	}

	stats, err := h.accountData().WipeOwnedData(r.Context(), user)
	if err != nil {
		h.audit.Record(r.Context(), user, "", audit.UserDataWipe, user.Email, "failed: "+err.Error(), h.clientIP(r))
		h.serverError(w, r, err)
		return
	}
	detail := "items=" + strconv.Itoa(stats.ItemsDeleted) +
		" shares=" + strconv.Itoa(stats.SharesDeleted) +
		" memberships=" + strconv.Itoa(stats.MembershipsLeft)
	h.audit.Record(r.Context(), user, "", audit.UserDataWipe, user.Email, detail, h.clientIP(r))
	res.Done = true
	res.Wiped = true
	res.Folders = stats.ItemsDeleted // surface total items under a generic count
	h.render(w, r, http.StatusOK, "import.html", "Import", user, sess, res)
}

func (h *Handler) handleImport(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	if !h.featureEnabled("web_jex_import") {
		h.notFound(w, r, "JEX import is disabled.")
		return
	}
	res := importResult{Email: user.Email}

	mode, err := jex.ParseMode(r.PostFormValue("mode"))
	if err != nil {
		res.Error = err.Error()
		h.render(w, r, http.StatusBadRequest, "import.html", "Import", user, sess, res)
		return
	}
	res.Mode = string(mode)

	// Overwrite permanently deletes local data first — require typed email.
	if mode == jex.ModeOverwrite {
		if !confirmMatchesEmail(r.PostFormValue("confirm"), user.Email) {
			res.Error = "Overwrite requires typing your account email to confirm all current notes will be deleted first."
			h.render(w, r, http.StatusBadRequest, "import.html", "Import", user, sess, res)
			return
		}
	}

	// Bound concurrency before touching the disk: the body cap limits one
	// upload's size, not how many run at once.
	select {
	case h.importSem <- struct{}{}:
		defer func() { <-h.importSem }()
	default:
		res.Error = "Another import or wipe is already running. Please try again in a few minutes."
		h.render(w, r, http.StatusServiceUnavailable, "import.html", "Import", user, sess, res)
		return
	}

	// The request body is already capped by ServeHTTP (jex.max_import_bytes).
	file, hdr, err := r.FormFile("file")
	if err != nil {
		res.Error = "Please choose a .jex file to upload."
		h.render(w, r, http.StatusBadRequest, "import.html", "Import", user, sess, res)
		return
	}
	defer file.Close()

	// Spool the upload to a private temp file rather than holding it in memory,
	// then import from disk. Removed as soon as the import returns.
	tmp, err := os.CreateTemp("", "noplin-web-import-*.jex")
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		tmp.Close()
		h.serverError(w, r, err)
		return
	}
	if _, err := io.Copy(tmp, file); err != nil {
		tmp.Close()
		// A MaxBytesReader trip surfaces here for oversized uploads.
		res.Error = "Upload failed or exceeded the size limit."
		h.render(w, r, http.StatusRequestEntityTooLarge, "import.html", "Import", user, sess, res)
		return
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		tmp.Close()
		h.serverError(w, r, err)
		return
	}

	if mode == jex.ModeOverwrite {
		if _, werr := h.accountData().WipeOwnedData(r.Context(), user); werr != nil {
			tmp.Close()
			h.audit.Record(r.Context(), user, "", audit.UserDataWipe, user.Email, "failed before overwrite import: "+werr.Error(), h.clientIP(r))
			h.serverError(w, r, werr)
			return
		}
		res.Wiped = true
	}

	stats, err := jex.ImportWithMode(r.Context(), h.items, h.st, user, tmp, mode)
	tmp.Close()
	res.Done = true
	if stats != nil {
		res.Folders, res.Notes, res.Resources = stats.Folders, stats.Notes, stats.Resources
		res.Tags, res.NoteTags, res.Skipped = stats.Tags, stats.NoteTags, stats.Skipped
		res.Updated, res.KeptLocal = stats.Updated, stats.KeptLocal
	}
	detail := string(mode)
	if hdr != nil {
		detail += " " + hdr.Filename
	}
	if err != nil {
		// Do not surface raw store/driver errors (paths, SQL) to the browser.
		res.Error = "Import failed. Check the archive format and try again."
		h.audit.Record(r.Context(), user, "", audit.JEXImport, detail, "failed: "+err.Error(), h.clientIP(r))
		h.log.Error("web: jex import failed", "user", user.ID, "mode", mode, "err", err)
		h.render(w, r, http.StatusOK, "import.html", "Import", user, sess, res)
		return
	}
	h.audit.Record(r.Context(), user, "", audit.JEXImport, detail,
		strconv.Itoa(res.Notes)+" notes, "+strconv.Itoa(res.Folders)+" folders imported", h.clientIP(r))
	h.render(w, r, http.StatusOK, "import.html", "Import", user, sess, res)
}
