// Package web implements Noplin's server-rendered web UI. It is a first-class
// Joplin client: every note/notebook mutation goes through service.Items,
// the same write path the sync API uses, so edits made in the browser record
// change-log rows and propagate to desktop/mobile clients via normal sync.
//
// All assets (templates, CSS, JS, the vendored live-preview editor bundle)
// are embedded with go:embed; the UI has no external network dependency at
// runtime.
//
// # Wiring
//
// New returns an http.Handler mounted at "/" (with /api/* served elsewhere):
//
//	web.New(cfg, st, auth, items, log, backupNow)
//
// backupNow is optional: pass nil to hide the admin backup page, or a
// function that runs a backup and returns the snapshot path. The web package
// does not implement backups itself; the server wires its own routine in.
package web

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	chromahtml "github.com/alecthomas/chroma/v2/formatters/html"
	"github.com/yuin/goldmark"
	highlighting "github.com/yuin/goldmark-highlighting/v2"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/util"

	"curtisanalytical.com/noplin/internal/audit"
	"curtisanalytical.com/noplin/internal/clientip"
	"curtisanalytical.com/noplin/internal/config"
	"curtisanalytical.com/noplin/internal/db"
	"curtisanalytical.com/noplin/internal/email"
	"curtisanalytical.com/noplin/internal/mathext"
	"curtisanalytical.com/noplin/internal/metrics"
	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/ratelimit"
	"curtisanalytical.com/noplin/internal/securitynotify"
	"curtisanalytical.com/noplin/internal/service"
	"curtisanalytical.com/noplin/internal/settings"
	"curtisanalytical.com/noplin/internal/store"
)

//go:embed templates
var templatesFS embed.FS

//go:embed static
var staticFS embed.FS

const sessionCookie = "noplin_session"
const flashCookie = "noplin_flash"

// pending2FACookie carries the signed, short-lived state between a correct
// password and the TOTP challenge on the web login flow.
const pending2FACookie = "noplin_2fa"

// pending2FATTL bounds how long the 2FA challenge stays valid after a correct
// password.
const pending2FATTL = 5 * time.Minute

// Content-Security-Policy for all HTML responses. script-src falls back to
// default-src 'self' (no inline scripts; app.js and the vendored editor
// bundle load from /static). style-src additionally allows 'unsafe-inline'
// because the CodeMirror-based editor injects its structural styles through
// a runtime <style> element (style-mod) and sets inline style attributes. The
// object-src/base-uri/frame-ancestors/form-action tighten the policy against
// plugin embeds, base-tag hijacking, framing and cross-origin form posts (L).
const csp = "default-src 'self'; img-src 'self' data:; style-src 'self' 'unsafe-inline'; " +
	"object-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'"

// Handler serves the web UI.
type Handler struct {
	cfg    config.Config
	st     store.Store
	auth   *service.Auth
	items  *service.Items
	shares *service.Shares
	twofa  *service.TwoFA
	mailer email.Sender
	// smtpTestSend, when non-nil, replaces the ad-hoc-config test delivery
	// used by the admin page's "test current form values" mode (tests).
	smtpTestSend func(cfg email.Config, to, appName, version string) error
	log          *slog.Logger
	mux          *http.ServeMux
	templates    map[string]*template.Template
	md           goldmark.Markdown
	limiter         *ratelimit.Limiter
	pubShareLimiter *ratelimit.Limiter
	secNotify       *securitynotify.Notifier
	baseHost        string
	backupNow       func(ctx context.Context) (string, error)
	now             func() int64
	trust           clientip.Trust
	settings        *settings.Service
	audit           *audit.Logger
	metrics         *metrics.Metrics
	dbHandle        *db.DB
	// version is the server build version (SetVersion); shown in diagnostics
	// such as the admin SMTP test email.
	version string
	// unlockKey signs the short-lived per-share "unlocked" cookie for
	// password-protected publish links. Random per process.
	unlockKey []byte
	// twoFAKey signs the pending-2FA challenge cookie. Random per process, so
	// a restart simply forces re-entry of the password.
	twoFAKey []byte
	// exportMu guards exporting, a set of user ids with a JEX export currently
	// streaming. One export per user at a time keeps a single account from
	// spawning many concurrent full-archive streams.
	exportMu  sync.Mutex
	exporting map[string]bool
	// bgSem bounds detached background work (SMTP sends); see background().
	// bgWG tracks in-flight jobs so tests can wait for them.
	bgSem chan struct{}
	bgWG  sync.WaitGroup
	// importSem caps concurrent JEX imports process-wide. Each in-flight
	// import spools the upload to a temp file AND re-spools every resource
	// blob into a second temp dir, so peak disk is roughly twice the archive
	// per import. Against the container's 1 GiB /tmp tmpfs, a handful of
	// concurrent 100 MiB uploads is enough to hit ENOSPC — and with a
	// read-only rootfs there is nowhere to fall back to.
	importSem chan struct{}
	// writeTimeout mirrors security.write_timeout. Long streaming responses
	// (JEX export, resource downloads) push their write deadline forward by
	// this much per chunk so the server-wide timeout bounds a stalled client
	// without truncating a legitimately slow, still-progressing transfer.
	writeTimeout time.Duration
}

// New builds the web UI handler. backupNow may be nil (hides the backup page);
// shares is the sharing/publishing control plane (must be non-nil). twofa is
// the 2FA service (must be non-nil). mailer may be nil when SMTP is disabled;
// email-backed features (password reset) then report themselves unconfigured.
// New builds the web UI handler as an http.Handler. See NewHandler for the
// concrete type (used by the serve boot flow to attach metrics).
func New(cfg config.Config, st store.Store, auth *service.Auth, items *service.Items, shares *service.Shares, twofa *service.TwoFA, mailer email.Sender, set *settings.Service, auditLog *audit.Logger, log *slog.Logger, backupNow func(ctx context.Context) (string, error)) http.Handler {
	return NewHandler(cfg, st, auth, items, shares, twofa, mailer, set, auditLog, log, backupNow)
}

// NewHandler builds the web UI handler. backupNow may be nil (hides the backup
// page); shares/twofa must be non-nil; mailer may be nil when SMTP is disabled.
// set carries DB-backed runtime settings (feature toggles/quota defaults);
// auditLog records security events (may be a no-op audit.New(nil, ...)).
func NewHandler(cfg config.Config, st store.Store, auth *service.Auth, items *service.Items, shares *service.Shares, twofa *service.TwoFA, mailer email.Sender, set *settings.Service, auditLog *audit.Logger, log *slog.Logger, backupNow func(ctx context.Context) (string, error)) *Handler {
	if set == nil {
		set = settings.NewService(st)
	}
	if auditLog == nil {
		auditLog = audit.New(st, log)
	}
	loginMax := cfg.Security.LoginMaxAttempts
	if loginMax <= 0 {
		loginMax = 20
	}
	loginWindow, err := cfg.LoginWindow()
	if err != nil {
		loginWindow = 15 * time.Minute
	}
	trust, _ := clientip.NewTrust(cfg.Security.TrustedProxies, cfg.Security.TrustedProxyCount)
	h := &Handler{
		cfg:       cfg,
		st:        st,
		auth:      auth,
		items:     items,
		shares:    shares,
		twofa:     twofa,
		mailer:    mailer,
		log:       log,
		mux:       http.NewServeMux(),
		templates: parseTemplates(),
		md: goldmark.New(
			goldmark.WithExtensions(
				extension.GFM,
				// LaTeX -> MathML on the server. Both the authenticated view and
				// the public publish page render math with no script and no CSP
				// change; see internal/mathext for the sanitizing wrapper.
				mathext.New(),
				// Syntax highlighting as class names only (WithClasses), never
				// inline styles: the public page's CSP has no script-src and its
				// stylesheet is inlined, so highlighting has to be pure markup.
				highlighting.NewHighlighting(
					highlighting.WithStyle(chromaStyleName),
					highlighting.WithFormatOptions(chromahtml.WithClasses(true)),
				),
			),
			// M9: sanitize link/image URLs (raw HTML stays escaped; WithUnsafe OFF).
			goldmark.WithParserOptions(parser.WithASTTransformers(
				util.Prioritized(urlSanitizer{}, 100))),
		),
		limiter:   ratelimit.New(loginMax, loginWindow),
		backupNow: backupNow,
		now:       func() int64 { return time.Now().UnixMilli() },
		trust:     trust,
		settings:  set,
		audit:     auditLog,
		exporting: make(map[string]bool),
		bgSem:     make(chan struct{}, maxBackgroundJobs),
		importSem: make(chan struct{}, maxConcurrentImports),
	}
	if u, err := url.Parse(cfg.BaseURL); err == nil {
		h.baseHost = u.Host
	}
	if t, err := cfg.ListenerTimeouts(); err == nil {
		h.writeTimeout = t.Write
	}
	h.unlockKey = make([]byte, 32)
	if _, err := rand.Read(h.unlockKey); err != nil {
		panic(err) // crypto/rand failure is not recoverable
	}
	h.twoFAKey = make([]byte, 32)
	if _, err := rand.Read(h.twoFAKey); err != nil {
		panic(err) // crypto/rand failure is not recoverable
	}
	// No injected mailer (production): deliver through the runtime SMTP
	// settings, re-resolved on every send so admin changes apply instantly.
	// Tests inject mocks; featureEnabled("smtp") still reports unconfigured
	// until a host and From address exist.
	if h.mailer == nil {
		h.mailer = email.NewDynamic(h.smtpRuntimeConfig)
	}
	h.routes()
	// Invite emails are dispatched by the service layer (so the sync-API path
	// notifies too); this handler supplies the SMTP-gated, pooled dispatcher.
	shares.SetInviteNotifier(h.InviteNotifier())
	return h
}

// SetLoginLimiter replaces the handler's own limiter with a shared instance.
// See api.Server.SetLoginLimiter: the two surfaces must share one per-account
// failure budget. nil is ignored.
func (h *Handler) SetLoginLimiter(l *ratelimit.Limiter) {
	if l != nil {
		h.limiter = l
	}
}

// SetPublicShareLimiter injects the higher-budget limiter for unauthenticated
// public share GETs (default ~5× login max).
func (h *Handler) SetPublicShareLimiter(l *ratelimit.Limiter) {
	if l != nil {
		h.pubShareLimiter = l
	}
}

// SetSecurityNotify wires rate-limit audit/email alerting.
func (h *Handler) SetSecurityNotify(n *securitynotify.Notifier) {
	h.secNotify = n
}

// rateLimitRefuse audits a rate-limit hit for admin review / optional email.
func (h *Handler) rateLimitRefuse(r *http.Request, kind, detail string) {
	if h.secNotify != nil {
		h.secNotify.RateLimitHit(r.Context(), kind, h.clientIP(r), detail)
	}
}

// passwordPolicyError returns a user-visible error if password fails policy.
func (h *Handler) passwordPolicyError(password string) error {
	return service.ValidatePassword(password, service.PolicyFromSettings(h.settings))
}

// SetMetrics attaches a metrics recorder; nil disables instrumentation.
func (h *Handler) SetMetrics(m *metrics.Metrics) { h.metrics = m }

// SetVersion records the server build version for diagnostics (the admin
// SMTP test email includes it).
func (h *Handler) SetVersion(v string) { h.version = v }

// versionString is the build version with a fallback for unstamped builds.
func (h *Handler) versionString() string {
	if h.version == "" {
		return "unknown"
	}
	return h.version
}

// SetDBHandle wires the live database handle so the admin database page can
// report health, schema version and table counts, and run pending migrations.
func (h *Handler) SetDBHandle(d *db.DB) { h.dbHandle = d }

// Mailer returns the live email sender (settings-backed when dynamic).
func (h *Handler) Mailer() email.Sender { return h.mailer }

// clientIP resolves the request's client IP honoring only trusted proxies.
func (h *Handler) clientIP(r *http.Request) string { return h.trust.From(r) }

// featureEnabled centralizes runtime feature gating. It consults the DB-backed
// settings layer first (settings.Service), falling back to the static config
// default. Runtime preconditions (e.g. a configured mailer) are ANDed in.
func (h *Handler) featureEnabled(name string) bool {
	switch name {
	case "smtp":
		// Beyond the toggle, delivery needs a host and a From address. Read
		// them directly (NOT via smtpRuntimeConfig): this gate runs on every
		// page render, including unauthenticated ones, and must never touch
		// the sealed password — resolving it here would let any visitor
		// trigger decrypt work and, after a key rotation, an error-log line
		// per request.
		host := h.settings.String(settings.SMTPHost, h.cfg.SMTP.Host)
		from := h.settings.String(settings.SMTPFrom, h.cfg.SMTP.From)
		return h.settings.Bool(settings.FeatureSMTP, h.cfg.SMTP.Enabled) &&
			h.mailer != nil && host != "" && from != ""
	case "twofa":
		return h.settings.Bool(settings.FeatureTwoFA, h.cfg.TwoFA.Enabled)
	case "publishing":
		return h.settings.Bool(settings.FeaturePublishing, h.cfg.Features.Publishing)
	case "folder_sharing":
		return h.settings.Bool(settings.FeatureFolderSharing, h.cfg.Features.FolderSharing)
	case "web_jex_import":
		return h.settings.Bool(settings.FeatureWebJEXImport, h.cfg.Features.WebJEXImport)
	case "web_jex_export":
		return h.settings.Bool(settings.FeatureWebJEXExport, h.cfg.Features.WebJEXExport)
	case "metrics":
		return h.settings.Bool(settings.FeatureMetrics, h.cfg.Metrics.Enabled)
	default:
		return false
	}
}

func (h *Handler) routes() {
	static, _ := fs.Sub(staticFS, "static")
	h.mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServer(http.FS(static))))

	// Generated (not embedded) stylesheet: syntax-highlighting classes.
	h.mux.HandleFunc("GET /css/chroma.css", h.handleChromaCSS)

	// Branding assets: unauthenticated (the login page and every page's
	// <head> render them before any session exists). Falls back to the
	// embedded default when no admin-uploaded asset is stored.
	h.mux.HandleFunc("GET /branding/logo", h.handleBrandingLogo)
	h.mux.HandleFunc("GET /branding/favicon", h.handleBrandingFavicon)
	h.mux.HandleFunc("GET /favicon.ico", h.handleBrandingFavicon)

	h.mux.HandleFunc("GET /login", h.handleLoginForm)
	h.mux.HandleFunc("POST /login", h.handleLogin)
	h.mux.HandleFunc("GET /login/2fa", h.handleLogin2FAForm)
	h.mux.HandleFunc("POST /login/2fa", h.handleLogin2FA)
	h.mux.HandleFunc("POST /logout", h.authed(h.handleLogout))

	// Password reset (email-gated; handlers report unconfigured when SMTP off).
	h.mux.HandleFunc("GET /forgot", h.handleForgotForm)
	h.mux.HandleFunc("POST /forgot", h.handleForgot)
	h.mux.HandleFunc("GET /reset/{token}", h.handleResetForm)
	h.mux.HandleFunc("POST /reset/{token}", h.handleReset)

	// Self-service account + 2FA enrollment.
	h.mux.HandleFunc("GET /account", h.authed(h.handleAccount))
	h.mux.HandleFunc("GET /account/password", h.authed(h.handleAccountPasswordForm))
	h.mux.HandleFunc("POST /account/password", h.authed(h.handleAccountPassword))
	h.mux.HandleFunc("POST /account/sessions/{id}/revoke", h.authed(h.handleAccountSessionRevoke))
	h.mux.HandleFunc("POST /account/2fa/setup", h.authed(h.handleAccount2FASetup))
	h.mux.HandleFunc("POST /account/2fa/enable", h.authed(h.handleAccount2FAEnable))
	h.mux.HandleFunc("POST /account/2fa/disable", h.authed(h.handleAccount2FADisable))
	h.mux.HandleFunc("POST /account/note_width", h.authed(h.handleAccountNoteWidth))

	h.mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/notebooks", http.StatusSeeOther)
	})

	h.mux.HandleFunc("GET /notebooks", h.authed(h.handleNotebooks))
	h.mux.HandleFunc("POST /notebooks", h.authed(h.handleNotebookCreate))
	h.mux.HandleFunc("POST /notebooks/{jopID}/delete", h.authed(h.handleNotebookDelete))
	h.mux.HandleFunc("GET /notebooks/{jopID}/notes", h.authed(h.handleNotebookNotes))

	h.mux.HandleFunc("POST /notes", h.authed(h.handleNoteCreate))
	h.mux.HandleFunc("GET /notes/{jopID}", h.authed(h.handleNoteView))
	h.mux.HandleFunc("GET /notes/{jopID}/edit", h.authed(h.handleNoteEdit))
	h.mux.HandleFunc("POST /notes/{jopID}", h.authed(h.handleNoteSave))
	// E2EE (Phase 9): browser fetches ciphertext + master keys, decrypts and
	// re-encrypts locally; the server only ever sees ciphertext.
	h.mux.HandleFunc("GET /notes/{jopID}/raw", h.authed(h.handleNoteRaw))
	h.mux.HandleFunc("POST /notes/{jopID}/raw", h.authed(h.handleNoteSaveEncrypted))
	h.mux.HandleFunc("POST /notes/{jopID}/delete", h.authed(h.handleNoteDelete))
	h.mux.HandleFunc("POST /notes/{jopID}/move", h.authed(h.handleNoteMove))
	// Note attachments: access-scoped resource streaming for the note view
	// (server-rendered <img> tags) and the client-side E2EE renderer.
	h.mux.HandleFunc("GET /resources/{resourceID}", h.authed(h.handleResource))
	h.mux.HandleFunc("POST /notes/{jopID}/publish", h.authed(h.handleNotePublish))
	h.mux.HandleFunc("POST /notes/{jopID}/unpublish", h.authed(h.handleNoteUnpublish))
	h.mux.HandleFunc("POST /notes/{jopID}/restore_backup", h.authed(h.handleNoteRestoreBackup))
	h.mux.HandleFunc("POST /notes/{jopID}/send_link", h.authed(h.handleNoteSendLink))
	h.mux.HandleFunc("POST /notes/{jopID}/share_user", h.authed(h.handleNoteShareUser))

	// Folder sharing + invitation controls (all authed + CSRF-protected).
	h.mux.HandleFunc("POST /notebooks/{jopID}/share", h.authed(h.handleNotebookShare))
	h.mux.HandleFunc("POST /shares/{shareID}/invite", h.authed(h.handleShareInvite))
	h.mux.HandleFunc("POST /shares/{shareID}/unshare", h.authed(h.handleShareUnshare))
	h.mux.HandleFunc("POST /shares/{shareID}/recipient_publish", h.authed(h.handleShareRecipientPublish))
	h.mux.HandleFunc("POST /shares/{shareID}/suspend", h.authed(h.handleShareSuspend))
	h.mux.HandleFunc("POST /share_users/{id}/accept", h.authed(h.handleShareUserAccept))
	h.mux.HandleFunc("POST /share_users/{id}/reject", h.authed(h.handleShareUserReject))
	h.mux.HandleFunc("POST /share_users/{id}/leave", h.authed(h.handleShareUserLeave))
	h.mux.HandleFunc("POST /share_users/{id}/remove", h.authed(h.handleShareUserRemove))
	h.mux.HandleFunc("POST /share_users/{id}/master_key", h.authed(h.handleShareUserSetMasterKey))
	h.mux.HandleFunc("POST /share_users/{id}/access", h.authed(h.handleShareUserAccess))

	// E2EE key material for browser-side folder-share sealing. The server
	// stays key-blind: private keys and master keys only ever travel in their
	// at-rest encrypted form.
	h.mux.HandleFunc("GET /e2ee/keys", h.authed(h.handleE2EEKeys))
	h.mux.HandleFunc("GET /e2ee/recipient_key", h.authed(h.handleE2EERecipientKey))
	h.mux.HandleFunc("POST /e2ee/master_keys", h.authed(h.handleE2EEMasterKeyAdd))

	// Public published-note page: OUTSIDE the authed wrapper. No session is
	// consulted; the share row is the sole authorization.
	h.mux.HandleFunc("GET /shares/{id}", h.handlePublicShare)
	h.mux.HandleFunc("POST /shares/{id}/unlock", h.handlePublicUnlock)
	h.mux.HandleFunc("GET /shares/{id}/edit", h.handlePublicEdit)
	h.mux.HandleFunc("POST /shares/{id}/save", h.handlePublicSave)
	h.mux.HandleFunc("GET /shares/{id}/resource/{resourceID}", h.handlePublicResource)

	h.mux.HandleFunc("GET /admin/users", h.adminOnly(h.handleAdminUsers))
	h.mux.HandleFunc("POST /admin/users", h.adminOnly(h.handleAdminUserCreate))
	h.mux.HandleFunc("POST /admin/users/{id}/toggle", h.adminOnly(h.handleAdminUserToggle))
	h.mux.HandleFunc("POST /admin/users/{id}/password", h.adminOnly(h.handleAdminUserPassword))
	h.mux.HandleFunc("POST /admin/users/{id}/force-reset", h.adminOnly(h.handleAdminUserForceReset))
	h.mux.HandleFunc("POST /admin/users/force-reset-all", h.adminOnly(h.handleAdminUsersForceResetAll))
	h.mux.HandleFunc("POST /admin/users/{id}/2fa/reset", h.adminOnly(h.handleAdminUser2FAReset))
	h.mux.HandleFunc("POST /admin/users/{id}/2fa/require", h.adminOnly(h.handleAdminUser2FARequire))
	h.mux.HandleFunc("POST /admin/users/{id}/quota", h.adminOnly(h.handleAdminUserQuota))

	h.mux.HandleFunc("GET /admin/backup", h.adminOnly(h.handleAdminBackup))
	h.mux.HandleFunc("POST /admin/backup/run", h.adminOnly(h.handleAdminBackupRun))
	h.mux.HandleFunc("POST /admin/backup/schedule", h.adminOnly(h.handleAdminBackupSchedule))

	// Phase 11 admin platform: runtime settings, database health, audit log.
	h.mux.HandleFunc("GET /admin/settings", h.adminOnly(h.handleAdminSettings))
	h.mux.HandleFunc("POST /admin/settings/{key}", h.adminOnly(h.handleAdminSettingSet))
	h.mux.HandleFunc("POST /admin/smtp", h.adminOnly(h.handleAdminSMTPSave))
	h.mux.HandleFunc("POST /admin/smtp/test", h.adminOnly(h.handleAdminSMTPTest))
	h.mux.HandleFunc("GET /admin/branding/{asset}/slot/{n}", h.adminOnly(h.handleAdminBrandingSlotPreview))
	h.mux.HandleFunc("POST /admin/branding/{asset}", h.adminOnly(h.handleAdminBrandingUpload))
	h.mux.HandleFunc("POST /admin/branding/{asset}/select", h.adminOnly(h.handleAdminBrandingSelect))
	h.mux.HandleFunc("POST /admin/branding/{asset}/slot/{n}/delete", h.adminOnly(h.handleAdminBrandingSlotDelete))
	h.mux.HandleFunc("GET /admin/database", h.adminOnly(h.handleAdminDatabase))
	h.mux.HandleFunc("POST /admin/database/migrate", h.adminOnly(h.handleAdminDatabaseMigrate))
	h.mux.HandleFunc("GET /admin/audit", h.adminOnly(h.handleAdminAudit))
	h.mux.HandleFunc("POST /admin/audit/trim", h.adminOnly(h.handleAdminAuditTrim))

	// Web JEX import: any logged-in user, into their own account (gated).
	h.mux.HandleFunc("GET /import", h.authed(h.handleImportForm))
	h.mux.HandleFunc("POST /import", h.authed(h.handleImport))
	h.mux.HandleFunc("POST /import/wipe", h.authed(h.handleImportWipe))

	// Web JEX export: any logged-in user, out of their own account (gated).
	// The manifest/item endpoints feed a later-phase browser-side decrypted
	// export; the server stays key-blind, handing out only stored bytes.
	h.mux.HandleFunc("GET /export", h.authed(h.handleExportForm))
	h.mux.HandleFunc("POST /export.jex", h.authed(h.handleExport))
	h.mux.HandleFunc("GET /export/manifest", h.authed(h.handleExportManifest))
	h.mux.HandleFunc("GET /export/item", h.authed(h.handleExportItem))
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Security-Policy", csp)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	// The password-reset token rides in the URL path (/reset/<token>), so any
	// navigation or subresource load from that page would otherwise put a live
	// account-takeover credential in a Referer log — a third party's, or our
	// own (the page's stylesheet and script requests carry it too).
	//
	// "strict-origin" sends only the origin, never the path, so the token can
	// never appear in a Referer — and it drops the header entirely on an
	// https->http downgrade.
	//
	// It must NOT be "no-referrer". Per the Fetch spec's "Append a request
	// `Origin` header" step, a non-CORS request with a method other than
	// GET/HEAD whose referrer policy is "no-referrer" has its Origin
	// serialized as the string "null" — and its Referer stripped. That makes
	// every browser form POST arrive with no usable origin at all, so
	// sameOrigin (which is what stands between us and CSRF) rejects the login,
	// password-reset and 2FA forms for every real browser while curl, which
	// sets its own headers, still passes. "same-origin" is also unsafe here:
	// it preserves Origin, but leaks the full /reset/<token> path in the
	// same-origin Referer that the reset page's own /static requests send.
	w.Header().Set("Referrer-Policy", "strict-origin")
	// M3: bound the request body for every mutating request so a single POST
	// can't force the server to buffer an oversized form/upload. The JEX import
	// route gets the larger, dedicated jex.max_import_bytes cap instead.
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		limit := h.cfg.Security.MaxWebRequestSize
		if r.URL.Path == "/import" {
			limit = h.cfg.JEX.MaxImportBytes
		}
		r.Body = http.MaxBytesReader(w, r.Body, limit)
	}
	if h.metrics == nil {
		h.mux.ServeHTTP(w, r)
		return
	}
	start := time.Now()
	rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
	h.mux.ServeHTTP(rec, r)
	h.metrics.ObserveHTTP("web", webRouteClass(r.URL.Path), r.Method, rec.status, time.Since(start))
}

// statusRecorder captures the response status for metrics.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

// Unwrap exposes the underlying ResponseWriter to http.ResponseController.
//
// Without it, wrapping the writer silently disables SetReadDeadline and
// SetWriteDeadline for everything downstream: ResponseController only matches
// a writer that implements the deadline methods directly or provides Unwrap.
// The streaming JEX export relies on pushing its write deadline forward, so a
// missing Unwrap here would let the server-wide WriteTimeout truncate a large
// export mid-stream — and the error is not surfaced to the client.
func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

// webRouteClass maps a path to a low-cardinality metric label.
func webRouteClass(path string) string {
	switch {
	case path == "/login" || path == "/login/2fa" || path == "/logout":
		return "auth"
	case strings.HasPrefix(path, "/static/"), strings.HasPrefix(path, "/css/"),
		strings.HasPrefix(path, "/branding/"), path == "/favicon.ico":
		return "static"
	case strings.HasPrefix(path, "/admin/"):
		return "admin"
	case strings.HasPrefix(path, "/notes"):
		return "notes"
	case strings.HasPrefix(path, "/notebooks"):
		return "notebooks"
	case strings.HasPrefix(path, "/shares") || strings.HasPrefix(path, "/share_users"):
		return "shares"
	case strings.HasPrefix(path, "/account"):
		return "account"
	case path == "/import" || strings.HasPrefix(path, "/export"):
		return "transfer"
	default:
		return "other"
	}
}

// --- auth middleware -------------------------------------------------------

type webHandler func(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session)

// session resolves the request's web session, or (nil, nil) if absent/invalid.
func (h *Handler) session(r *http.Request) (*model.User, *model.Session, error) {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return nil, nil, nil
	}
	return h.auth.SessionUser(r.Context(), c.Value, model.SessionWeb)
}

// authed wraps a handler requiring a valid web session, enforcing CSRF on
// non-GET requests. Unauthenticated requests redirect to /login.
func (h *Handler) authed(next webHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, sess, err := h.session(r)
		if err != nil {
			h.serverError(w, r, err)
			return
		}
		if user == nil {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		// Forced password change: a user on an admin-issued temporary password
		// is confined to the change form (and logout) until they set their
		// own. This runs BEFORE the 2FA-enrollment gate so a user under both
		// flags lands here first; /account/password is enrollment-exempt for
		// the same reason (no redirect loop). Ordering note: the login-time
		// TOTP challenge is pre-session, so this post-session gate can never
		// bypass it.
		if user.MustChangePassword && !passwordChangeExempt(r.URL.Path) {
			http.Redirect(w, r, "/account/password", http.StatusSeeOther)
			return
		}
		// Forced enrollment: an admin-required user who hasn't enabled 2FA is
		// confined to the account/logout pages until they finish setup.
		if h.featureEnabled("twofa") && user.TOTPRequired && !user.TOTPEnabled && !enrollmentExempt(r.URL.Path) {
			http.Redirect(w, r, "/account", http.StatusSeeOther)
			return
		}
		if r.Method != http.MethodGet {
			// Multipart forms (the JEX import upload) must be parsed with
			// ParseMultipartForm so the csrf field is available to the CSRF
			// check; ParseForm alone leaves PostForm empty for multipart, and
			// then PostFormValue never re-parses. A small in-memory budget
			// spills large file parts to private temp files on disk.
			var perr error
			if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
				perr = r.ParseMultipartForm(1 << 20)
			} else {
				perr = r.ParseForm()
			}
			if perr != nil {
				// An upload that trips the MaxBytesReader installed in
				// ServeHTTP surfaces here as a parse failure, so reporting
				// every parse failure as "malformed" sends the user hunting
				// for a corrupt file when the real problem is the size cap
				// (jex.max_import_bytes on /import,
				// security.max_web_request_size everywhere else). Name the
				// limit that was hit — it is the value the operator has to
				// raise.
				var tooBig *http.MaxBytesError
				if errors.As(perr, &tooBig) {
					h.renderError(w, r, http.StatusRequestEntityTooLarge,
						fmt.Sprintf("Upload exceeds the server's size limit of %d bytes.", tooBig.Limit))
					return
				}
				h.forbidden(w, r, "Malformed form submission.")
				return
			}
			if !h.checkCSRF(r, sess) {
				h.forbidden(w, r, "Invalid or missing CSRF token.")
				return
			}
		}
		next(w, r, user, sess)
	}
}

// adminOnly is authed plus an IsAdmin check.
func (h *Handler) adminOnly(next webHandler) http.HandlerFunc {
	inner := h.authed(func(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
		if !user.IsAdmin {
			h.forbidden(w, r, "Administrator access required.")
			return
		}
		next(w, r, user, sess)
	})
	return inner
}

// checkCSRF verifies the origin/referer host and the form CSRF token. When
// sess is nil (the login POST, which has no session yet) only the
// origin/referer host is checked.
func (h *Handler) checkCSRF(r *http.Request, sess *model.Session) bool {
	if !h.sameOrigin(r) {
		return false
	}
	if sess == nil {
		return true
	}
	got := r.PostFormValue("csrf")
	return subtle.ConstantTimeCompare([]byte(got), []byte(sess.CSRFToken)) == 1
}

// sameOrigin reports whether the request's Origin/Referer matches the
// configured BaseURL host. When a header is present it must match. When BOTH
// are absent it fails closed (M6) — except in dev, where the test harness and
// non-browser tools post without these headers. Real browsers always send at
// least one on a cross-document POST, so prod loses nothing.
func (h *Handler) sameOrigin(r *http.Request) bool {
	check := func(header string) (bool, bool) {
		v := r.Header.Get(header)
		if v == "" {
			return false, false
		}
		u, err := url.Parse(v)
		if err != nil || u.Host == "" {
			return true, false
		}
		return true, u.Host == h.baseHost
	}
	if present, ok := check("Origin"); present {
		return ok
	}
	if present, ok := check("Referer"); present {
		return ok
	}
	// Both absent: fail closed unless running in dev.
	return h.cfg.Env == "dev"
}

// --- rendering -------------------------------------------------------------

// staticAssetVersion is the cache-buster for embedded /static assets,
// referenced by templates as ?v={{.AssetVersion}}. Bump it whenever an
// embedded static file changes behavior (e.g. render.js).
const staticAssetVersion = "8"

// pageData is the common template context; Data carries per-page values.
type pageData struct {
	Title     string
	User      *model.User
	CSRFToken string
	Flash     string
	Backup    bool // backup admin page available (backupNow non-nil)
	TwoFA     bool // 2FA globally available
	SMTP      bool // email features available
	WebImport bool // web JEX import available
	WebExport bool // web JEX export available
	// AppName is the branding override (or "Noplin"), shown in the page
	// title and the nav brand link. LogoVersion/FaviconVersion are
	// cache-buster query values for the /branding/* asset URLs, bumped on
	// each admin upload/reset.
	AppName        string
	LogoVersion    string
	FaviconVersion string
	// AssetVersion cache-busts embedded /static asset URLs (see
	// staticAssetVersion).
	AssetVersion string
	// NoteWidthPx is the effective note text width for this viewer (system
	// default, or the user's override when allowed); layout.html emits it as
	// the --textcap CSS variable on <main>.
	NoteWidthPx int64
	// ImportMax is jex.max_import_bytes as a human-readable label, shown on
	// the import form. A user who only learns the ceiling exists by uploading
	// past it has already spent the upload.
	ImportMax string
	// Sidebar, when non-nil, makes layout.html render the persistent
	// notebooks sidebar alongside the page body (note-centric pages only).
	Sidebar *sidebarData
	Data    any
}

// humanSize renders a byte count as a compact MiB/GiB label for the UI.
func humanSize(n int64) string {
	const mib = 1 << 20
	switch {
	case n <= 0:
		return ""
	case n >= 1<<30 && n%(1<<30) == 0:
		return fmt.Sprintf("%d GiB", n/(1<<30))
	case n%mib == 0:
		return fmt.Sprintf("%d MiB", n/mib)
	default:
		return fmt.Sprintf("%.1f MiB", float64(n)/mib)
	}
}

func parseTemplates() map[string]*template.Template {
	funcs := template.FuncMap{
		// dict builds a map from alternating key/value args, letting the
		// recursive foldertree template pass both nodes and the selected id.
		"dict": func(pairs ...any) map[string]any {
			m := make(map[string]any, len(pairs)/2)
			for i := 0; i+1 < len(pairs); i += 2 {
				k, _ := pairs[i].(string)
				m[k] = pairs[i+1]
			}
			return m
		},
		// shareStatus labels a recipient's invitation response.
		"shareStatus": func(s model.ShareUserStatus) string {
			switch s {
			case model.ShareAccepted:
				return "accepted"
			case model.ShareRejected:
				return "rejected"
			default:
				return "pending"
			}
		},
		// accessLabel labels a recipient's read/write capability.
		"accessLabel": func(canWrite bool) string {
			if canWrite {
				return "read/write"
			}
			return "read-only"
		},
	}
	pages := []string{
		"login.html", "login_2fa.html", "notebooks.html", "note.html", "note_edit.html",
		"admin_users.html", "admin_backup.html", "error.html",
		"account.html", "account_password.html", "twofa_codes.html", "forgot.html", "reset.html",
		"admin_settings.html", "admin_database.html", "admin_audit.html", "import.html",
		"export.html",
	}
	out := make(map[string]*template.Template, len(pages)+1)
	for _, p := range pages {
		out[p] = template.Must(template.New("layout.html").Funcs(funcs).
			ParseFS(templatesFS, "templates/layout.html", "templates/foldertree.html", "templates/"+p))
	}
	// The public publish page is deliberately standalone: it does NOT extend
	// the authenticated layout (no nav, no session, its own minimal chrome).
	out["public_share.html"] = template.Must(template.New("public_share.html").Funcs(funcs).
		ParseFS(templatesFS, "templates/public_share.html"))
	return out
}

func (h *Handler) render(w http.ResponseWriter, r *http.Request, status int, page, title string, user *model.User, sess *model.Session, data any) {
	h.renderPage(w, r, status, page, title, user, sess, nil, data)
}

// renderWithSidebar is render plus the persistent notebooks sidebar (see
// sidebarData/sidebarFor in notes.go), for note-centric pages: /notebooks,
// note view and note edit.
func (h *Handler) renderWithSidebar(w http.ResponseWriter, r *http.Request, status int, page, title string, user *model.User, sess *model.Session, sidebar *sidebarData, data any) {
	h.renderPage(w, r, status, page, title, user, sess, sidebar, data)
}

func (h *Handler) renderPage(w http.ResponseWriter, r *http.Request, status int, page, title string, user *model.User, sess *model.Session, sidebar *sidebarData, data any) {
	t, ok := h.templates[page]
	if !ok {
		h.serverError(w, r, nil)
		return
	}
	pd := pageData{Title: title, User: user, Data: data, Flash: h.takeFlash(w, r),
		Backup: h.backupNow != nil, TwoFA: h.featureEnabled("twofa"), SMTP: h.featureEnabled("smtp"),
		WebImport: h.featureEnabled("web_jex_import"), WebExport: h.featureEnabled("web_jex_export"),
		ImportMax: humanSize(h.cfg.JEX.MaxImportBytes), Sidebar: sidebar,
		AppName:        h.appName(),
		LogoVersion:    h.settings.String(settings.BrandingLogoVersion, "0"),
		FaviconVersion: h.settings.String(settings.BrandingFaviconVersion, "0"),
		AssetVersion:   staticAssetVersion,
		NoteWidthPx:    h.effectiveNoteWidth(user)}
	if sess != nil {
		pd.CSRFToken = sess.CSRFToken
	}
	var buf bytes.Buffer
	if err := t.ExecuteTemplate(&buf, "layout.html", pd); err != nil {
		h.log.Error("web: template render failed", "page", page, "err", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	// L-series: authenticated pages may carry personal note content; keep them
	// out of shared/proxy caches and browser back-forward disk cache.
	w.Header().Set("Cache-Control", "private, no-store")
	w.WriteHeader(status)
	buf.WriteTo(w)
}

// --- errors & flash --------------------------------------------------------

func (h *Handler) serverError(w http.ResponseWriter, r *http.Request, err error) {
	if err != nil {
		h.log.Error("web: server error", "path", r.URL.Path, "err", err)
	}
	h.renderError(w, r, http.StatusInternalServerError, "Something went wrong.")
}

func (h *Handler) forbidden(w http.ResponseWriter, r *http.Request, msg string) {
	h.renderError(w, r, http.StatusForbidden, msg)
}

func (h *Handler) notFound(w http.ResponseWriter, r *http.Request, msg string) {
	h.renderError(w, r, http.StatusNotFound, msg)
}

func (h *Handler) renderError(w http.ResponseWriter, r *http.Request, status int, msg string) {
	user, sess, _ := h.session(r)
	h.render(w, r, status, "error.html", "Error", user, sess, msg)
}

func (h *Handler) setFlash(w http.ResponseWriter, msg string) {
	http.SetCookie(w, &http.Cookie{
		Name:     flashCookie,
		Value:    url.QueryEscape(msg),
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   h.cfg.Web.SecureCookies,
	})
}

// takeFlash reads and clears the flash cookie.
func (h *Handler) takeFlash(w http.ResponseWriter, r *http.Request) string {
	c, err := r.Cookie(flashCookie)
	if err != nil || c.Value == "" {
		return ""
	}
	http.SetCookie(w, &http.Cookie{
		Name: flashCookie, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: h.cfg.Web.SecureCookies,
	})
	msg, err := url.QueryUnescape(c.Value)
	if err != nil {
		return ""
	}
	return msg
}

// --- pending 2FA challenge cookie ------------------------------------------

// enrollmentExempt reports whether a path stays reachable while a
// forced-enrollment user completes 2FA setup.
func enrollmentExempt(path string) bool {
	switch path {
	case "/account", "/account/2fa/setup", "/account/2fa/enable", "/account/2fa/disable",
		"/account/password", "/logout":
		return true
	}
	return false
}

// passwordChangeExempt reports whether a path stays reachable while a
// must-change-password user completes their forced reset.
func passwordChangeExempt(path string) bool {
	switch path {
	case "/account/password", "/logout":
		return true
	}
	return false
}

// setPending2FA issues the signed challenge cookie binding a user id and a
// short expiry. It is consumed by GET/POST /login/2fa to finish the login.
func (h *Handler) setPending2FA(w http.ResponseWriter, userID string) {
	exp := h.now() + pending2FATTL.Milliseconds()
	payload := userID + "|" + strconv.FormatInt(exp, 10)
	mac := hmac.New(sha256.New, h.twoFAKey)
	mac.Write([]byte(payload))
	val := base64.RawURLEncoding.EncodeToString([]byte(payload)) + "." +
		base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	http.SetCookie(w, &http.Cookie{
		Name:     pending2FACookie,
		Value:    val,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   h.cfg.Web.SecureCookies,
		MaxAge:   int(pending2FATTL.Seconds()),
	})
}

// readPending2FA validates the challenge cookie and returns the pending user
// id, or ("", false) if absent, tampered, or expired.
func (h *Handler) readPending2FA(r *http.Request) (string, bool) {
	c, err := r.Cookie(pending2FACookie)
	if err != nil {
		return "", false
	}
	rawPayload, rawMAC, ok := strings.Cut(c.Value, ".")
	if !ok {
		return "", false
	}
	payload, err := base64.RawURLEncoding.DecodeString(rawPayload)
	if err != nil {
		return "", false
	}
	gotMAC, err := base64.RawURLEncoding.DecodeString(rawMAC)
	if err != nil {
		return "", false
	}
	mac := hmac.New(sha256.New, h.twoFAKey)
	mac.Write(payload)
	if !hmac.Equal(gotMAC, mac.Sum(nil)) {
		return "", false
	}
	userID, expStr, ok := strings.Cut(string(payload), "|")
	if !ok {
		return "", false
	}
	exp, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil || h.now() > exp {
		return "", false
	}
	return userID, true
}

func (h *Handler) clearPending2FA(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name: pending2FACookie, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: h.cfg.Web.SecureCookies,
	})
}

// MinPasswordLen is the minimum accepted password length across every path
// that sets one: self-service reset, admin create, admin reset and the CLI.
// The floor previously existed only on the self-service path, so an admin or
// the CLI could create a one-character password — including for an admin
// account, whose password is a single factor for the sync API by design.
const MinPasswordLen = 8
