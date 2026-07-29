package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"curtisanalytical.com/noplin/internal/audit"
	"curtisanalytical.com/noplin/internal/email"
	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/ratelimit"
	"curtisanalytical.com/noplin/internal/settings"
)

// Admin-configurable SMTP.
//
// The [smtp] section of the config file acts only as a SEED: on the first
// boot where none of the smtp.* keys exist in the database (fresh install, or
// first boot after upgrading to this feature), its values are copied into the
// runtime settings. From then on the database is authoritative — the admin
// settings page edits it live, and config-file changes are ignored.
//
// The password is never stored in the clear: it is sealed with the server
// key (the same AES-GCM the 2FA secrets use) and stored with an "enc:"
// prefix. It is never echoed back to the admin page.

// smtpEncPrefix marks a sealed smtp.password setting value.
const smtpEncPrefix = "enc:"

// smtpTestTimeout bounds the synchronous admin test send. Comfortably inside
// the 5m default write timeout, but far shorter, since an admin is waiting.
const smtpTestTimeout = 20 * time.Second

// smtpRuntimeConfig assembles the effective SMTP configuration from runtime
// settings, falling back to the config file only for keys the database has
// never stored (i.e. before seeding).
func (h *Handler) smtpRuntimeConfig() email.Config {
	c, _ := h.smtpRuntimeConfigChecked()
	return c
}

// smtpRuntimeConfigChecked is smtpRuntimeConfig plus a non-empty problem
// string when the stored password exists but cannot be unsealed (rotated
// server key) — a condition that otherwise surfaces only as a mystifying
// downstream auth failure with an empty password.
func (h *Handler) smtpRuntimeConfigChecked() (email.Config, string) {
	problem := ""
	c := email.Config{
		Enabled:  h.settings.Bool(settings.FeatureSMTP, h.cfg.SMTP.Enabled),
		Host:     h.settings.String(settings.SMTPHost, h.cfg.SMTP.Host),
		Port:     int(h.settings.Int(settings.SMTPPort, int64(h.cfg.SMTP.Port))),
		Username: h.settings.String(settings.SMTPUsername, h.cfg.SMTP.Username),
		From:     h.settings.String(settings.SMTPFrom, h.cfg.SMTP.From),
		TLSMode:  h.settings.String(settings.SMTPTLSMode, h.cfg.SMTP.TLSMode),
	}
	if c.Port <= 0 || c.Port > 65535 {
		c.Port = 587
	}
	if c.TLSMode == "" {
		c.TLSMode = "starttls"
	}
	if raw, fromDB := h.settings.Lookup(settings.SMTPPassword); fromDB {
		switch {
		case raw == "":
			c.Password = ""
		case strings.HasPrefix(raw, smtpEncPrefix):
			plain, err := h.twofa.DecryptSecret(strings.TrimPrefix(raw, smtpEncPrefix))
			if err != nil {
				// Wrong/rotated server key. Auth will fail loudly at send
				// time; log the real cause once here.
				h.log.Error("web: smtp password unsealing failed (server key changed?)", "err", err)
				problem = "The stored SMTP password could not be decrypted (server key changed?) — re-enter the password and save it."
			}
			c.Password = plain
		default:
			c.Password = raw // legacy/hand-inserted plaintext value
		}
	} else {
		c.Password = h.cfg.SMTP.Password
	}
	return c, problem
}

// SeedSMTPFromConfig copies the config file's [smtp] section into the runtime
// settings when NO smtp.* key exists in the database yet. Called once at
// boot; idempotent and a no-op on every boot thereafter (the database is
// authoritative once any key exists, even if the admin cleared its value).
func (h *Handler) SeedSMTPFromConfig(ctx context.Context) error {
	for _, k := range []string{
		settings.SMTPHost, settings.SMTPPort, settings.SMTPUsername,
		settings.SMTPPassword, settings.SMTPFrom, settings.SMTPTLSMode,
	} {
		if _, fromDB := h.settings.Lookup(k); fromDB {
			return nil
		}
	}
	c := h.cfg.SMTP
	if c.Host == "" && !c.Enabled {
		return nil // nothing configured; leave the settings untouched
	}
	var errs []error
	save := func(key, value string) {
		if err := h.settings.SetString(ctx, key, value); err != nil {
			errs = append(errs, err)
		}
	}
	save(settings.SMTPHost, c.Host)
	save(settings.SMTPPort, strconv.Itoa(c.Port))
	save(settings.SMTPUsername, c.Username)
	save(settings.SMTPFrom, c.From)
	save(settings.SMTPTLSMode, c.TLSMode)
	if c.Password == "" {
		save(settings.SMTPPassword, "")
	} else if enc, err := h.twofa.EncryptSecret(c.Password); err != nil {
		errs = append(errs, err)
	} else {
		save(settings.SMTPPassword, smtpEncPrefix+enc)
	}
	// Seed the feature toggle too, unless the admin has already set it.
	if _, fromDB := h.settings.Lookup(settings.FeatureSMTP); !fromDB {
		if err := h.settings.SetBool(ctx, settings.FeatureSMTP, c.Enabled); err != nil {
			errs = append(errs, err)
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	h.log.Info("smtp settings seeded from config file (database is authoritative from now on)",
		"host", c.Host, "enabled", c.Enabled)
	return nil
}

// smtpSettingsView is the admin-page projection of the SMTP configuration.
// The password never leaves the server; only whether one is set.
type smtpSettingsView struct {
	Enabled     bool
	Host        string
	Port        int
	Username    string
	From        string
	TLSMode     string
	PasswordSet bool
	Source      string // "db" once any smtp.* key exists, else "config/default"
}

func (h *Handler) smtpSettingsView() smtpSettingsView {
	c := h.smtpRuntimeConfig()
	src := "config/default"
	if _, fromDB := h.settings.Lookup(settings.SMTPHost); fromDB {
		src = "db"
	}
	return smtpSettingsView{
		Enabled: h.settings.Bool(settings.FeatureSMTP, h.cfg.SMTP.Enabled),
		Host:    c.Host, Port: c.Port, Username: c.Username,
		From: c.From, TLSMode: c.TLSMode,
		PasswordSet: c.Password != "",
		Source:      src,
	}
}

// validSMTPToken rejects values that could break out of an SMTP command or a
// message header: whitespace and control characters have no place in a host,
// username local display, or address field.
func validSMTPToken(s string) bool {
	for _, r := range s {
		if r <= ' ' || r == 0x7f {
			return false
		}
	}
	return true
}

// smtpForm is the validated non-secret part of the SMTP settings form.
type smtpForm struct {
	Host    string
	Port    int
	User    string
	From    string
	TLSMode string
}

// parseSMTPForm validates the host/port/username/from/tls_mode fields of a
// posted SMTP form. On invalid input it returns a non-empty user-facing
// message. Shared by the save handler and the test handler's override mode.
func parseSMTPForm(r *http.Request) (smtpForm, string) {
	var f smtpForm
	f.Host = strings.TrimSpace(r.PostFormValue("host"))
	if f.Host != "" && (!validSMTPToken(f.Host) || len(f.Host) > 255) {
		return f, "SMTP host must be a plain host name without spaces."
	}
	f.Port = 587
	if p := strings.TrimSpace(r.PostFormValue("port")); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return f, "SMTP port must be a number between 1 and 65535."
		}
		f.Port = n
	}
	f.User = strings.TrimSpace(r.PostFormValue("username"))
	if !validSMTPToken(f.User) || len(f.User) > 255 {
		return f, "SMTP username must not contain spaces or control characters."
	}
	f.From = strings.TrimSpace(r.PostFormValue("from"))
	if f.From != "" && (!validSMTPToken(f.From) || !strings.Contains(f.From, "@") || len(f.From) > 254) {
		return f, "From address must be a plain email address."
	}
	f.TLSMode = r.PostFormValue("tls_mode")
	switch f.TLSMode {
	case "starttls", "tls", "none":
	default:
		return f, "TLS mode must be starttls, tls or none."
	}
	return f, ""
}

// handleAdminSMTPSave (POST /admin/smtp) saves the whole SMTP form at once.
// An empty password field means "unchanged"; the clear_password checkbox
// removes the stored password.
func (h *Handler) handleAdminSMTPSave(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	fail := func(msg string) {
		h.setFlash(w, msg)
		http.Redirect(w, r, "/admin/settings", http.StatusSeeOther)
	}

	form, msg := parseSMTPForm(r)
	if msg != "" {
		fail(msg)
		return
	}
	host, port, username, from, tlsMode := form.Host, form.Port, form.User, form.From, form.TLSMode

	ctx := r.Context()
	var errs []error
	save := func(key, value string) {
		if err := h.settings.SetString(ctx, key, value); err != nil {
			errs = append(errs, err)
		}
	}
	save(settings.SMTPHost, host)
	save(settings.SMTPPort, strconv.Itoa(port))
	save(settings.SMTPUsername, username)
	save(settings.SMTPFrom, from)
	save(settings.SMTPTLSMode, tlsMode)

	pwDetail := "password unchanged"
	if r.PostFormValue("clear_password") == "1" {
		save(settings.SMTPPassword, "")
		pwDetail = "password cleared"
	} else if pw := r.PostFormValue("password"); pw != "" {
		enc, err := h.twofa.EncryptSecret(pw)
		if err != nil {
			h.serverError(w, r, err)
			return
		}
		save(settings.SMTPPassword, smtpEncPrefix+enc)
		pwDetail = "password updated"
	}
	if err := errors.Join(errs...); err != nil {
		h.serverError(w, r, err)
		return
	}

	// Audit without secrets: host/port/from/tls plus what happened to the
	// password, never its value.
	detail := "host=" + host + " port=" + strconv.Itoa(port) + " from=" + from +
		" tls=" + tlsMode + " username_set=" + strconv.FormatBool(username != "") +
		" " + pwDetail
	h.audit.Record(ctx, user, "", audit.SMTPChange, "smtp", detail, h.clientIP(r))
	h.setFlash(w, "SMTP settings saved.")
	http.Redirect(w, r, "/admin/settings", http.StatusSeeOther)
}

// smtpTestResult is the JSON verdict of a test send. HTTP status is always
// 200 for a completed diagnostic; ok carries the verdict.
type smtpTestResult struct {
	OK      bool   `json:"ok"`
	Message string `json:"message"`
	Detail  string `json:"detail,omitempty"` // raw error text for the technical-detail view
	Stage   string `json:"stage,omitempty"`  // SMTP conversation stage, or "timeout"
}

// handleAdminSMTPTest (POST /admin/smtp/test) sends the diagnostic email —
// app name and server version — to the given address, synchronously, and
// reports the outcome. Rate-limited per admin.
//
// Two request shapes:
//   - Plain form post (no JS): only "to" is sent; the SAVED settings are used
//     and the outcome lands in a flash after a redirect, as always.
//   - The admin page's fetch: posts the whole settings form (host present)
//     with Accept: application/json. The test then uses the form's CURRENT
//     values — a blank password falls back to the stored one — so settings
//     can be probed without saving each attempt, and the verdict is returned
//     as JSON with a Diagnose()d explanation.
func (h *Handler) handleAdminSMTPTest(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	wantsJSON := strings.Contains(r.Header.Get("Accept"), "application/json")
	respond := func(res smtpTestResult) {
		if wantsJSON {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(res)
			return
		}
		h.setFlash(w, res.Message)
		http.Redirect(w, r, "/admin/settings", http.StatusSeeOther)
	}
	failMsg := func(msg string) { respond(smtpTestResult{OK: false, Message: msg}) }

	if !h.limiter.Allow(ratelimit.SMTPTestActorKey(user.ID)) {
		failMsg("Too many test emails. Please wait a few minutes and try again.")
		return
	}
	to := strings.TrimSpace(r.PostFormValue("to"))
	if to == "" || len(to) > 254 || !validSMTPToken(to) || !strings.Contains(to, "@") {
		failMsg("Enter a valid recipient email address.")
		return
	}

	// Resolve what to test: the posted form values (override mode, used by
	// the admin page's fetch) or the saved settings (plain form post).
	override := strings.TrimSpace(r.PostFormValue("host")) != ""
	var send func() error
	if override {
		form, msg := parseSMTPForm(r)
		if msg != "" {
			failMsg(msg)
			return
		}
		if form.From == "" {
			failMsg("Enter a From address to test with.")
			return
		}
		cfg := email.Config{
			Enabled: true, Host: form.Host, Port: form.Port,
			Username: form.User, From: form.From, TLSMode: form.TLSMode,
		}
		if cfg.Password = r.PostFormValue("password"); cfg.Password == "" && cfg.Username != "" {
			stored, problem := h.smtpRuntimeConfigChecked()
			if problem != "" {
				failMsg(problem)
				return
			}
			cfg.Password = stored.Password
		}
		send = func() error { return h.sendSMTPTest(cfg, to) }
	} else {
		if !h.featureEnabled("smtp") {
			failMsg("SMTP is not configured or the Email (SMTP) feature is disabled — save a host and From address first.")
			return
		}
		if _, problem := h.smtpRuntimeConfigChecked(); problem != "" {
			failMsg(problem)
			return
		}
		version := h.version
		if version == "" {
			version = "unknown"
		}
		send = func() error { return email.SendTestEmail(h.mailer, to, h.appName(), version) }
	}

	// Synchronous on purpose — the admin wants the verdict — but bounded:
	// the SMTP client has no context plumbing, so a stuck conversation is
	// abandoned to finish (or fail) in the background after the deadline.
	errCh := make(chan error, 1)
	go func() { errCh <- send() }()
	var result string
	select {
	case err := <-errCh:
		if err != nil {
			result = "failed: " + err.Error()
			friendly, detail := email.Diagnose(err)
			res := smtpTestResult{OK: false, Message: friendly, Detail: detail}
			var se *email.SendError
			if errors.As(err, &se) {
				res.Stage = string(se.Stage)
			}
			if !wantsJSON {
				res.Message = "Test email failed: " + err.Error()
			}
			respond(res)
		} else {
			result = "sent"
			respond(smtpTestResult{OK: true, Message: "Test email sent to " + to + "."})
		}
	case <-time.After(smtpTestTimeout):
		result = "timeout"
		respond(smtpTestResult{
			OK: false, Stage: "timeout",
			Message: "Test email timed out after " + smtpTestTimeout.String() + " — check host, port and TLS mode.",
		})
	}
	h.audit.Record(r.Context(), user, "", audit.SMTPTest, "smtp",
		"to="+to+" override="+strconv.FormatBool(override)+" result="+result, h.clientIP(r))
}

// sendSMTPTest delivers the diagnostic email with an ad-hoc configuration
// (the test page's override mode). Swappable via the smtpTestSend field for
// tests.
func (h *Handler) sendSMTPTest(cfg email.Config, to string) error {
	version := h.version
	if version == "" {
		version = "unknown"
	}
	if h.smtpTestSend != nil {
		return h.smtpTestSend(cfg, to, h.appName(), version)
	}
	return email.SendTestEmail(email.NewSender(cfg), to, h.appName(), version)
}
