package web

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"curtisanalytical.com/noplin/internal/audit"
	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/securitynotify"
	"curtisanalytical.com/noplin/internal/service"
	"curtisanalytical.com/noplin/internal/settings"
	"curtisanalytical.com/noplin/internal/store"
)

// featureItem describes one toggleable setting on the admin settings page.
type featureItem struct {
	Key       string
	Label     string
	Effective bool
	Source    string // "db" or "default"
}

// featureDefs lists the boolean feature settings and how to read their config
// default, in display order.
func (h *Handler) featureDefs() []struct {
	Key, Label string
	ConfigDef  bool
} {
	defs := []struct {
		Key, Label string
		ConfigDef  bool
	}{
		{settings.FeatureSMTP, "Email (SMTP)", h.cfg.SMTP.Enabled},
		{settings.FeatureTwoFA, "Two-factor authentication", h.cfg.TwoFA.Enabled},
		{settings.FeaturePublishing, "Note publishing", h.cfg.Features.Publishing},
		{settings.FeatureFolderSharing, "Folder sharing", h.cfg.Features.FolderSharing},
		{settings.FeatureWebJEXImport, "Web JEX import", h.cfg.Features.WebJEXImport},
		{settings.FeatureWebJEXExport, "Web JEX export", h.cfg.Features.WebJEXExport},
		{settings.FeatureDeltaWithItems, "Delta with items (faster sync)", h.cfg.Features.DeltaWithItems},
		{settings.FeatureMetrics, "Prometheus metrics", h.cfg.Metrics.Enabled},
	}
	// Security alert checkboxes (default off).
	for _, a := range securitynotify.AlertSettingsMeta() {
		defs = append(defs, struct {
			Key, Label string
			ConfigDef  bool
		}{a.Key, a.Label, false})
	}
	return defs
}

type adminSettingsData struct {
	Features []featureItem
	Quota    int64
	// QuotaMB is Quota rendered in mebibytes (1 MB = 1048576 bytes) for the
	// admin form; the stored setting and the config file stay in bytes.
	QuotaMB  string
	QuotaSrc string
	// NoteWidth is the effective system-default note text width in px, with
	// NoteWidthSrc its origin; NoteWidthOverride reports whether users may
	// override it on /account (a UI-behavior setting, not a feature gate).
	NoteWidth            int64
	NoteWidthSrc         string
	NoteWidthOverride    bool
	NoteWidthOverrideSrc string
	SMTP                 smtpSettingsView
	// Branding: current app-name override (and its source) plus the
	// logo/favicon gallery cards (logo first, favicon second).
	AppName    string
	AppNameSrc string
	Galleries  []brandingGalleryView
	// Version is the server build version, so an admin can tell what is
	// actually running without shell access.
	Version string
	// Password policy (applied only when a password is set or changed).
	PwMinLength      int
	PwRequireUpper   bool
	PwRequireLower   bool
	PwRequireDigit   bool
	PwRequireSpecial bool
}

func (h *Handler) handleAdminSettings(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	var feats []featureItem
	for _, d := range h.featureDefs() {
		_, fromDB := h.settings.Lookup(d.Key)
		src := "default"
		if fromDB {
			src = "db"
		}
		feats = append(feats, featureItem{
			Key: d.Key, Label: d.Label,
			Effective: h.settings.Bool(d.Key, d.ConfigDef),
			Source:    src,
		})
	}
	_, quotaFromDB := h.settings.Lookup(settings.QuotaDefaultMaxTotalSize)
	quotaSrc := "default"
	if quotaFromDB {
		quotaSrc = "db"
	}
	_, appNameFromDB := h.settings.Lookup(settings.BrandingAppName)
	appNameSrc := "default"
	if appNameFromDB {
		appNameSrc = "db"
	}
	quota := h.settings.Int(settings.QuotaDefaultMaxTotalSize, h.cfg.Quota.DefaultMaxTotalSize)
	_, widthFromDB := h.settings.Lookup(settings.NotesMaxWidthDefault)
	widthSrc := "default"
	if widthFromDB {
		widthSrc = "db"
	}
	_, widthOvrFromDB := h.settings.Lookup(settings.NotesMaxWidthOverride)
	widthOvrSrc := "default"
	if widthOvrFromDB {
		widthOvrSrc = "db"
	}
	logoGallery, err := h.brandingGalleryView(r.Context(), "logo")
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	faviconGallery, err := h.brandingGalleryView(r.Context(), "favicon")
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	pol := service.PolicyFromSettings(h.settings)
	h.render(w, r, http.StatusOK, "admin_settings.html", "Settings", user, sess, adminSettingsData{
		Features:             feats,
		PwMinLength:          pol.MinLength,
		PwRequireUpper:       pol.RequireUpper,
		PwRequireLower:       pol.RequireLower,
		PwRequireDigit:       pol.RequireDigit,
		PwRequireSpecial:     pol.RequireSpecial,
		Quota:                quota,
		QuotaMB:              formatMB(quota),
		QuotaSrc:             quotaSrc,
		NoteWidth:            h.effectiveNoteWidth(nil),
		NoteWidthSrc:         widthSrc,
		NoteWidthOverride:    h.settings.Bool(settings.NotesMaxWidthOverride, true),
		NoteWidthOverrideSrc: widthOvrSrc,
		SMTP:                 h.smtpSettingsView(),
		AppName:              h.appName(),
		AppNameSrc:           appNameSrc,
		Galleries:            []brandingGalleryView{logoGallery, faviconGallery},
		Version:              h.versionString(),
	})
}

// mbBytes is one mebibyte: the admin UI's "MB" (1 KB = 1024 bytes).
const mbBytes = 1 << 20

// formatMB renders a byte count as MB for the admin form, trimming trailing
// zeros (104857600 -> "100", 1572864 -> "1.5").
func formatMB(bytes int64) string {
	s := strconv.FormatFloat(float64(bytes)/mbBytes, 'f', 2, 64)
	s = strings.TrimRight(s, "0")
	return strings.TrimRight(s, ".")
}

// parseMB parses the admin form's MB value (integer or decimal, >= 0) into
// bytes, rounding to the nearest byte.
func parseMB(s string) (int64, error) {
	f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil {
		return 0, err
	}
	// NaN slips past both range comparisons (all comparisons with NaN are
	// false) and int64(NaN) is implementation-defined — reject explicitly.
	// The cap is far above any sane quota but far below int64 overflow.
	if math.IsNaN(f) || f < 0 || f > 1<<40 {
		return 0, strconv.ErrRange
	}
	return int64(f*mbBytes + 0.5), nil
}

// knownSettingKey reports whether key is a setting the admin UI may change.
func knownSettingKey(key string) bool {
	switch key {
	case settings.FeatureSMTP, settings.FeatureTwoFA, settings.FeaturePublishing,
		settings.FeatureFolderSharing, settings.FeatureWebJEXImport, settings.FeatureWebJEXExport,
		settings.FeatureDeltaWithItems, settings.FeatureMetrics, settings.QuotaDefaultMaxTotalSize,
		settings.BrandingAppName, settings.NotesMaxWidthDefault, settings.NotesMaxWidthOverride,
		service.PasswordMinLength, service.PasswordRequireUpper, service.PasswordRequireLower,
		service.PasswordRequireDigit, service.PasswordRequireSpecial:
		return true
	}
	for _, a := range securitynotify.AlertSettingsMeta() {
		if a.Key == key {
			return true
		}
	}
	return false
}

func (h *Handler) handleAdminSettingSet(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	key := r.PathValue("key")
	if !knownSettingKey(key) {
		h.notFound(w, r, "Unknown setting.")
		return
	}
	action := r.PostFormValue("action")
	var detail string
	var err error
	switch {
	case action == "reset":
		err = h.settings.Delete(r.Context(), key)
		detail = key + " = (config default)"
	case key == settings.QuotaDefaultMaxTotalSize:
		// The form takes MB (1 MB = 1048576 bytes); the setting stays bytes.
		n, perr := parseMB(r.PostFormValue("value"))
		if perr != nil {
			h.setFlash(w, "Quota must be a non-negative number of MB (0 = unlimited).")
			http.Redirect(w, r, "/admin/settings", http.StatusSeeOther)
			return
		}
		err = h.settings.SetInt(r.Context(), key, n)
		detail = key + " = " + strconv.FormatInt(n, 10) + " bytes (" + formatMB(n) + " MB)"
	case key == settings.NotesMaxWidthDefault:
		n, perr := strconv.ParseInt(strings.TrimSpace(r.PostFormValue("value")), 10, 64)
		if perr != nil || n <= 0 {
			h.setFlash(w, "Note width must be a number of pixels between 600 and 3840.")
			http.Redirect(w, r, "/admin/settings", http.StatusSeeOther)
			return
		}
		n = clampNoteWidth(n)
		err = h.settings.SetInt(r.Context(), key, n)
		detail = key + " = " + strconv.FormatInt(n, 10) + " px"
	case key == service.PasswordMinLength:
		n, perr := strconv.ParseInt(strings.TrimSpace(r.PostFormValue("value")), 10, 64)
		if perr != nil || n < 1 || n > 72 {
			h.setFlash(w, "Minimum password length must be between 1 and 72.")
			http.Redirect(w, r, "/admin/settings", http.StatusSeeOther)
			return
		}
		err = h.settings.SetInt(r.Context(), key, n)
		detail = key + " = " + strconv.FormatInt(n, 10)
	case key == settings.BrandingAppName:
		v, verr := validateAppName(r.PostFormValue("value"))
		if verr != nil {
			h.setFlash(w, "App name "+verr.Error()+".")
			http.Redirect(w, r, "/admin/settings", http.StatusSeeOther)
			return
		}
		if v == "" {
			err = h.settings.Delete(r.Context(), key)
			detail = key + " = (config default)"
		} else {
			err = h.settings.SetString(r.Context(), key, v)
			detail = key + " = " + v
		}
	default:
		v := r.PostFormValue("value") == "true"
		err = h.settings.SetBool(r.Context(), key, v)
		detail = key + " = " + strconv.FormatBool(v)
	}
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	act := audit.SettingsChange
	switch key {
	case settings.QuotaDefaultMaxTotalSize:
		act = audit.QuotaChange
	case settings.BrandingAppName:
		act = audit.BrandingChange
	}
	h.audit.Record(r.Context(), user, "", act, key, detail, h.clientIP(r))
	h.setFlash(w, "Setting updated: "+detail)
	http.Redirect(w, r, "/admin/settings", http.StatusSeeOther)
}

// auditTables is the fixed set of tables the database page counts.
var auditTables = []string{
	"users", "items", "sessions", "changes", "shares", "share_users",
	"user_items", "share_edit_backups", "audit_log", "settings",
}

type tableCount struct {
	Table string
	Count int64
}

type adminDatabaseData struct {
	// Version is the server build version (see adminSettingsData.Version).
	Version       string
	Driver        string
	Reachable     bool
	LatencyMillis int64
	SchemaVersion int
	// PendingMigrations lists the migration files not yet applied; when it
	// is empty the "run migrations" button renders disabled.
	PendingMigrations []string
	Tables            []tableCount
	Error             string
}

func (h *Handler) handleAdminDatabase(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	data := adminDatabaseData{Version: h.versionString(), Driver: h.cfg.DB.Driver}
	if data.Driver == "" {
		data.Driver = "sqlite"
	}
	if h.dbHandle == nil {
		data.Error = "database handle unavailable"
		h.render(w, r, http.StatusOK, "admin_database.html", "Database", user, sess, data)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	start := time.Now()
	if err := h.dbHandle.Reader.PingContext(ctx); err != nil {
		data.Error = err.Error()
		h.render(w, r, http.StatusOK, "admin_database.html", "Database", user, sess, data)
		return
	}
	data.Reachable = true
	data.LatencyMillis = time.Since(start).Milliseconds()

	if v, err := h.schemaVersion(ctx); err == nil {
		data.SchemaVersion = v
	}
	if names, err := h.dbHandle.Pending(ctx); err != nil {
		data.Error = "pending migrations: " + err.Error()
	} else {
		data.PendingMigrations = names
	}
	for _, tbl := range auditTables {
		var n int64
		// Table names are from a fixed internal allowlist, never user input.
		if err := h.dbHandle.Reader.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+tbl).Scan(&n); err == nil {
			data.Tables = append(data.Tables, tableCount{Table: tbl, Count: n})
		}
	}
	h.render(w, r, http.StatusOK, "admin_database.html", "Database", user, sess, data)
}

func (h *Handler) schemaVersion(ctx context.Context) (int, error) {
	var v int
	err := h.dbHandle.Reader.QueryRowContext(ctx, "SELECT COALESCE(MAX(version), 0) FROM schema_migrations").Scan(&v)
	return v, err
}

func (h *Handler) handleAdminDatabaseMigrate(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	if h.dbHandle == nil {
		h.notFound(w, r, "Database handle unavailable.")
		return
	}
	// Defense in depth behind the disabled button: when nothing is pending,
	// skip the migration machinery (and the audit record) entirely. A
	// Pending error falls through to Migrate, which will surface it.
	if names, err := h.dbHandle.Pending(r.Context()); err == nil && len(names) == 0 {
		h.setFlash(w, "No pending migrations.")
		http.Redirect(w, r, "/admin/database", http.StatusSeeOther)
		return
	}
	if err := h.dbHandle.Migrate(r.Context()); err != nil {
		h.setFlash(w, "Migration failed: "+err.Error())
		http.Redirect(w, r, "/admin/database", http.StatusSeeOther)
		return
	}
	h.audit.Record(r.Context(), user, "", audit.MigrationRun, "database", "ran pending migrations", h.clientIP(r))
	h.setFlash(w, "Pending migrations applied.")
	http.Redirect(w, r, "/admin/database", http.StatusSeeOther)
}

type auditRow struct {
	Time   string
	Actor  string
	Action string
	Target string
	Detail string
	IP     string
}

type adminAuditData struct {
	Rows       []auditRow
	Actor      string
	Action     string
	NextBefore int64 // id cursor for the next page (0 = no more)
}

const auditPageSize = 50

func (h *Handler) handleAdminAudit(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	f := store.AuditFilter{
		Actor:  r.URL.Query().Get("actor"),
		Action: r.URL.Query().Get("action"),
		Limit:  auditPageSize,
	}
	if b, err := strconv.ParseInt(r.URL.Query().Get("before"), 10, 64); err == nil {
		f.BeforeID = b
	}
	entries, err := h.audit.Query(r.Context(), f)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	data := adminAuditData{Actor: f.Actor, Action: f.Action}
	for _, e := range entries {
		actor := e.ActorEmail
		if actor == "" {
			actor = e.ActorUserID
		}
		data.Rows = append(data.Rows, auditRow{
			Time:   time.UnixMilli(e.CreatedTime).UTC().Format("2006-01-02 15:04:05"),
			Actor:  actor,
			Action: e.Action,
			Target: e.Target,
			Detail: e.Detail,
			IP:     e.IP,
		})
	}
	if len(entries) == auditPageSize {
		data.NextBefore = entries[len(entries)-1].ID
	}
	h.render(w, r, http.StatusOK, "admin_audit.html", "Audit log", user, sess, data)
}

// Trim-age bounds: the 7-day floor is a product guarantee (recent activity
// always stays queryable); the ceiling only rejects nonsense.
const (
	auditTrimMinDays = 7
	auditTrimMaxDays = 36500
)

// createAuditArchive creates <dir>/<UTC yyyymmdd-hhmm>.auditlog exclusively
// (0600). The name is built only from the server clock; a same-minute
// collision retries with a -1, -2… suffix. O_EXCL means an existing file —
// or a planted symlink — is never opened, only skipped.
func createAuditArchive(dir string, now time.Time) (*os.File, string, error) {
	base := now.UTC().Format("20060102-1504")
	for i := 0; ; i++ {
		name := base
		if i > 0 {
			name = fmt.Sprintf("%s-%d", base, i)
		}
		name += ".auditlog"
		f, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
		if err == nil {
			return f, name, nil
		}
		if !os.IsExist(err) || i >= 10 {
			return nil, "", err
		}
	}
}

// syncDir fsyncs a directory so a freshly created file's directory entry is
// as durable as the file's contents.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// handleAdminAuditTrim archives audit entries older than a chosen number of
// days into the backup directory, then deletes them. The ordering is the
// safety invariant: the archive must be durably on disk (fsync + close)
// before any row is deleted, and the delete is bounded by the highest id the
// export saw, so nothing appended mid-trim can be deleted un-archived.
func (h *Handler) handleAdminAuditTrim(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	days, err := strconv.ParseInt(r.PostFormValue("days"), 10, 64)
	if err != nil || days < auditTrimMinDays || days > auditTrimMaxDays {
		h.setFlash(w, fmt.Sprintf("Trim age must be a whole number of days, %d or more.", auditTrimMinDays))
		http.Redirect(w, r, "/admin/audit", http.StatusSeeOther)
		return
	}
	cutoff := h.now() - days*86_400_000

	dir := h.cfg.Backup.Dir
	if err := os.MkdirAll(dir, 0o700); err != nil {
		h.setFlash(w, "Audit archive failed, nothing deleted: "+err.Error())
		http.Redirect(w, r, "/admin/audit", http.StatusSeeOther)
		return
	}
	f, name, err := createAuditArchive(dir, time.Now())
	if err != nil {
		h.setFlash(w, "Audit archive failed, nothing deleted: "+err.Error())
		http.Redirect(w, r, "/admin/audit", http.StatusSeeOther)
		return
	}
	path := filepath.Join(dir, name)

	count, maxID, exportErr := h.audit.Export(r.Context(), cutoff, f)
	if exportErr == nil && count == 0 {
		f.Close()
		os.Remove(path)
		h.setFlash(w, fmt.Sprintf("No audit entries older than %d days; nothing to trim.", days))
		http.Redirect(w, r, "/admin/audit", http.StatusSeeOther)
		return
	}
	if exportErr == nil {
		exportErr = f.Sync()
	}
	if cerr := f.Close(); exportErr == nil {
		exportErr = cerr
	}
	if exportErr == nil {
		// The file's data is durable; its directory entry is not until the
		// directory itself is synced. Without this, a power loss after the
		// delete could leave the archive unreachable — the rows' only copy.
		exportErr = syncDir(dir)
	}
	if exportErr != nil {
		os.Remove(path)
		h.setFlash(w, "Audit archive failed, nothing deleted: "+exportErr.Error())
		http.Redirect(w, r, "/admin/audit", http.StatusSeeOther)
		return
	}

	n, delErr := h.audit.DeleteThrough(r.Context(), cutoff, maxID)
	if delErr != nil {
		// The archive is durable; re-running the trim re-archives the same
		// rows (harmless duplication, never loss).
		h.setFlash(w, fmt.Sprintf("Archive %s written, but deleting rows failed: %s. Run the trim again.", name, delErr.Error()))
		http.Redirect(w, r, "/admin/audit", http.StatusSeeOther)
		return
	}
	h.audit.Record(r.Context(), user, "", audit.AuditTrim, name, fmt.Sprintf("count=%d cutoff_days=%d", n, days), h.clientIP(r))
	h.setFlash(w, fmt.Sprintf("Archived and removed %d audit entries older than %d days to %s.", n, days, name))
	http.Redirect(w, r, "/admin/audit", http.StatusSeeOther)
}

func (h *Handler) handleAdminUserQuota(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	id := r.PathValue("id")
	n, err := parseMB(r.PostFormValue("max_total_size_mb"))
	if err != nil {
		h.setFlash(w, "Quota must be a non-negative number of MB (0 = unlimited).")
		http.Redirect(w, r, "/admin/users", http.StatusSeeOther)
		return
	}
	var email string
	err = h.st.WriteTx(r.Context(), func(q store.Q) error {
		target, err := q.UserByID(r.Context(), id)
		if err != nil {
			return err
		}
		if target == nil {
			return nil
		}
		email = target.Email
		target.MaxTotalSize = n
		target.UpdatedTime = h.now()
		return q.UpdateUser(r.Context(), target)
	})
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	h.audit.Record(r.Context(), user, "", audit.QuotaChange, email,
		"max_total_size = "+strconv.FormatInt(n, 10), h.clientIP(r))
	h.setFlash(w, "Quota updated.")
	http.Redirect(w, r, "/admin/users", http.StatusSeeOther)
}
