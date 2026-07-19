// Package web implements Noplin's server-rendered web UI. It is a first-class
// Joplin client: every note/notebook mutation goes through service.Items,
// the same write path the sync API uses, so edits made in the browser record
// change-log rows and propagate to desktop/mobile clients via normal sync.
//
// All assets (templates, CSS, JS, the vendored EasyMDE editor) are embedded
// with go:embed; the UI has no external network dependency at runtime.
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
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/util"

	"curtisanalytical.com/noplin/internal/config"
	"curtisanalytical.com/noplin/internal/email"
	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/service"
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
// default-src 'self' (no inline scripts; app.js and the vendored EasyMDE load
// from /static). style-src additionally allows 'unsafe-inline' because
// EasyMDE/CodeMirror set inline style attributes on editor elements.
const csp = "default-src 'self'; img-src 'self' data:; style-src 'self' 'unsafe-inline'"

// Handler serves the web UI.
type Handler struct {
	cfg       config.Config
	st        store.Store
	auth      *service.Auth
	items     *service.Items
	shares    *service.Shares
	twofa     *service.TwoFA
	mailer    email.Sender
	log       *slog.Logger
	mux       *http.ServeMux
	templates map[string]*template.Template
	md        goldmark.Markdown
	limiter   *loginLimiter
	baseHost  string
	backupNow func(ctx context.Context) (string, error)
	now       func() int64
	// unlockKey signs the short-lived per-share "unlocked" cookie for
	// password-protected publish links. Random per process.
	unlockKey []byte
	// twoFAKey signs the pending-2FA challenge cookie. Random per process, so
	// a restart simply forces re-entry of the password.
	twoFAKey []byte
}

// New builds the web UI handler. backupNow may be nil (hides the backup page);
// shares is the sharing/publishing control plane (must be non-nil). twofa is
// the 2FA service (must be non-nil). mailer may be nil when SMTP is disabled;
// email-backed features (password reset) then report themselves unconfigured.
func New(cfg config.Config, st store.Store, auth *service.Auth, items *service.Items, shares *service.Shares, twofa *service.TwoFA, mailer email.Sender, log *slog.Logger, backupNow func(ctx context.Context) (string, error)) http.Handler {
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
			goldmark.WithExtensions(extension.GFM),
			// M9: sanitize link/image URLs (raw HTML stays escaped; WithUnsafe OFF).
			goldmark.WithParserOptions(parser.WithASTTransformers(
				util.Prioritized(urlSanitizer{}, 100))),
		),
		limiter:   newLoginLimiter(10, 15*time.Minute),
		backupNow: backupNow,
		now:       func() int64 { return time.Now().UnixMilli() },
	}
	if u, err := url.Parse(cfg.BaseURL); err == nil {
		h.baseHost = u.Host
	}
	h.unlockKey = make([]byte, 32)
	if _, err := rand.Read(h.unlockKey); err != nil {
		panic(err) // crypto/rand failure is not recoverable
	}
	h.twoFAKey = make([]byte, 32)
	if _, err := rand.Read(h.twoFAKey); err != nil {
		panic(err) // crypto/rand failure is not recoverable
	}
	h.routes()
	return h
}

// featureEnabled centralizes runtime feature gating. Phase 11 will add a
// DB-backed settings layer; routing every check through here means that layer
// can later override the static config in one place.
func (h *Handler) featureEnabled(name string) bool {
	switch name {
	case "smtp":
		return h.cfg.SMTP.Enabled && h.mailer != nil
	case "twofa":
		return h.cfg.TwoFA.Enabled
	default:
		return false
	}
}

func (h *Handler) routes() {
	static, _ := fs.Sub(staticFS, "static")
	h.mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServer(http.FS(static))))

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
	h.mux.HandleFunc("POST /account/2fa/setup", h.authed(h.handleAccount2FASetup))
	h.mux.HandleFunc("POST /account/2fa/enable", h.authed(h.handleAccount2FAEnable))
	h.mux.HandleFunc("POST /account/2fa/disable", h.authed(h.handleAccount2FADisable))

	h.mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/notebooks", http.StatusSeeOther)
	})

	h.mux.HandleFunc("GET /notebooks", h.authed(h.handleNotebooks))
	h.mux.HandleFunc("POST /notebooks", h.authed(h.handleNotebookCreate))

	h.mux.HandleFunc("POST /notes", h.authed(h.handleNoteCreate))
	h.mux.HandleFunc("GET /notes/{jopID}", h.authed(h.handleNoteView))
	h.mux.HandleFunc("GET /notes/{jopID}/edit", h.authed(h.handleNoteEdit))
	h.mux.HandleFunc("POST /notes/{jopID}", h.authed(h.handleNoteSave))
	// E2EE (Phase 9): browser fetches ciphertext + master keys, decrypts and
	// re-encrypts locally; the server only ever sees ciphertext.
	h.mux.HandleFunc("GET /notes/{jopID}/raw", h.authed(h.handleNoteRaw))
	h.mux.HandleFunc("POST /notes/{jopID}/raw", h.authed(h.handleNoteSaveEncrypted))
	h.mux.HandleFunc("POST /notes/{jopID}/delete", h.authed(h.handleNoteDelete))
	h.mux.HandleFunc("POST /notes/{jopID}/publish", h.authed(h.handleNotePublish))
	h.mux.HandleFunc("POST /notes/{jopID}/unpublish", h.authed(h.handleNoteUnpublish))

	// Folder sharing + invitation controls (all authed + CSRF-protected).
	h.mux.HandleFunc("POST /notebooks/{jopID}/share", h.authed(h.handleNotebookShare))
	h.mux.HandleFunc("POST /shares/{shareID}/invite", h.authed(h.handleShareInvite))
	h.mux.HandleFunc("POST /shares/{shareID}/unshare", h.authed(h.handleShareUnshare))
	h.mux.HandleFunc("POST /share_users/{id}/accept", h.authed(h.handleShareUserAccept))
	h.mux.HandleFunc("POST /share_users/{id}/reject", h.authed(h.handleShareUserReject))
	h.mux.HandleFunc("POST /share_users/{id}/leave", h.authed(h.handleShareUserLeave))
	h.mux.HandleFunc("POST /share_users/{id}/remove", h.authed(h.handleShareUserRemove))

	// Public published-note page: OUTSIDE the authed wrapper. No session is
	// consulted; the share row is the sole authorization.
	h.mux.HandleFunc("GET /shares/{id}", h.handlePublicShare)
	h.mux.HandleFunc("POST /shares/{id}/unlock", h.handlePublicUnlock)
	h.mux.HandleFunc("GET /shares/{id}/resource/{resourceID}", h.handlePublicResource)

	h.mux.HandleFunc("GET /admin/users", h.adminOnly(h.handleAdminUsers))
	h.mux.HandleFunc("POST /admin/users", h.adminOnly(h.handleAdminUserCreate))
	h.mux.HandleFunc("POST /admin/users/{id}/toggle", h.adminOnly(h.handleAdminUserToggle))
	h.mux.HandleFunc("POST /admin/users/{id}/password", h.adminOnly(h.handleAdminUserPassword))
	h.mux.HandleFunc("POST /admin/users/{id}/2fa/reset", h.adminOnly(h.handleAdminUser2FAReset))
	h.mux.HandleFunc("POST /admin/users/{id}/2fa/require", h.adminOnly(h.handleAdminUser2FARequire))

	h.mux.HandleFunc("GET /admin/backup", h.adminOnly(h.handleAdminBackup))
	h.mux.HandleFunc("POST /admin/backup/run", h.adminOnly(h.handleAdminBackupRun))
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Security-Policy", csp)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	h.mux.ServeHTTP(w, r)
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
		// Forced enrollment: an admin-required user who hasn't enabled 2FA is
		// confined to the account/logout pages until they finish setup.
		if h.featureEnabled("twofa") && user.TOTPRequired && !user.TOTPEnabled && !enrollmentExempt(r.URL.Path) {
			http.Redirect(w, r, "/account", http.StatusSeeOther)
			return
		}
		if r.Method != http.MethodGet {
			if err := r.ParseForm(); err != nil {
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

// sameOrigin reports whether the request's Origin/Referer (if any) matches the
// configured BaseURL host. A missing header passes (non-browser clients).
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
	return true
}

// --- rendering -------------------------------------------------------------

// pageData is the common template context; Data carries per-page values.
type pageData struct {
	Title     string
	User      *model.User
	CSRFToken string
	Flash     string
	Backup    bool // backup admin page available (backupNow non-nil)
	TwoFA     bool // 2FA globally available
	SMTP      bool // email features available
	Data      any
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
		"account.html", "twofa_codes.html", "forgot.html", "reset.html",
	}
	out := make(map[string]*template.Template, len(pages)+1)
	for _, p := range pages {
		out[p] = template.Must(template.New("layout.html").Funcs(funcs).
			ParseFS(templatesFS, "templates/layout.html", "templates/"+p))
	}
	// The public publish page is deliberately standalone: it does NOT extend
	// the authenticated layout (no nav, no session, its own minimal chrome).
	out["public_share.html"] = template.Must(template.New("public_share.html").Funcs(funcs).
		ParseFS(templatesFS, "templates/public_share.html"))
	return out
}

func (h *Handler) render(w http.ResponseWriter, r *http.Request, status int, page, title string, user *model.User, sess *model.Session, data any) {
	t, ok := h.templates[page]
	if !ok {
		h.serverError(w, r, nil)
		return
	}
	pd := pageData{Title: title, User: user, Data: data, Flash: h.takeFlash(w, r),
		Backup: h.backupNow != nil, TwoFA: h.featureEnabled("twofa"), SMTP: h.featureEnabled("smtp")}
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
	case "/account", "/account/2fa/setup", "/account/2fa/enable", "/account/2fa/disable", "/logout":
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
