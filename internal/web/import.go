package web

import (
	"io"
	"net/http"
	"os"
	"strconv"

	"curtisanalytical.com/noplin/internal/audit"
	"curtisanalytical.com/noplin/internal/jex"
	"curtisanalytical.com/noplin/internal/model"
)

func (h *Handler) handleImportForm(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	if !h.featureEnabled("web_jex_import") {
		h.notFound(w, r, "JEX import is disabled.")
		return
	}
	h.render(w, r, http.StatusOK, "import.html", "Import", user, sess, nil)
}

// importResult carries the post-import summary shown to the user.
type importResult struct {
	Done      bool
	Folders   int
	Notes     int
	Resources int
	Tags      int
	NoteTags  int
	Skipped   []string
	Error     string
}

func (h *Handler) handleImport(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	if !h.featureEnabled("web_jex_import") {
		h.notFound(w, r, "JEX import is disabled.")
		return
	}
	// Bound concurrency before touching the disk: the body cap limits one
	// upload's size, not how many run at once.
	select {
	case h.importSem <- struct{}{}:
		defer func() { <-h.importSem }()
	default:
		h.render(w, r, http.StatusServiceUnavailable, "import.html", "Import", user, sess,
			importResult{Error: "Another import is already running. Please try again in a few minutes."})
		return
	}

	// The request body is already capped by ServeHTTP (jex.max_import_bytes).
	file, hdr, err := r.FormFile("file")
	if err != nil {
		h.render(w, r, http.StatusBadRequest, "import.html", "Import", user, sess,
			importResult{Error: "Please choose a .jex file to upload."})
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
		h.render(w, r, http.StatusRequestEntityTooLarge, "import.html", "Import", user, sess,
			importResult{Error: "Upload failed or exceeded the size limit."})
		return
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		tmp.Close()
		h.serverError(w, r, err)
		return
	}

	stats, err := jex.Import(r.Context(), h.items, h.st, user, tmp)
	tmp.Close()
	res := importResult{Done: true}
	if stats != nil {
		res.Folders, res.Notes, res.Resources = stats.Folders, stats.Notes, stats.Resources
		res.Tags, res.NoteTags, res.Skipped = stats.Tags, stats.NoteTags, stats.Skipped
	}
	detail := ""
	if hdr != nil {
		detail = hdr.Filename
	}
	if err != nil {
		res.Error = err.Error()
		h.audit.Record(r.Context(), user, "", audit.JEXImport, detail, "failed: "+err.Error(), h.clientIP(r))
		h.render(w, r, http.StatusOK, "import.html", "Import", user, sess, res)
		return
	}
	h.audit.Record(r.Context(), user, "", audit.JEXImport, detail,
		strconv.Itoa(res.Notes)+" notes, "+strconv.Itoa(res.Folders)+" folders imported", h.clientIP(r))
	h.render(w, r, http.StatusOK, "import.html", "Import", user, sess, res)
}
