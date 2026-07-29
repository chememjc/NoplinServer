package web

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/textproto"
	"net/url"
	"strings"
	"testing"

	"curtisanalytical.com/noplin/internal/audit"
	"curtisanalytical.com/noplin/internal/config"
	"curtisanalytical.com/noplin/internal/email"
	"curtisanalytical.com/noplin/internal/settings"
	"curtisanalytical.com/noplin/internal/store"
)

// postFormJSON posts a form with Accept: application/json (the admin page's
// fetch shape) and returns the response plus its body.
func (e *testEnv) postFormJSON(path string, form url.Values) (*http.Response, string) {
	e.t.Helper()
	req, err := http.NewRequest(http.MethodPost, e.srv.URL+path, strings.NewReader(form.Encode()))
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := e.client.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, string(b)
}

// seedableSMTPConfig fills the [smtp] config section with the fixture used by
// the seeding tests.
func seedableSMTPConfig(c *config.Config) {
	c.SMTP.Enabled = true
	c.SMTP.Host = "smtp.cfg.local"
	c.SMTP.Port = 2525
	c.SMTP.Username = "u"
	c.SMTP.Password = "secretpw"
	c.SMTP.From = "n@cfg.local"
	c.SMTP.TLSMode = "none"
}

// smtpSettingsSnapshot reads the raw smtp.* rows straight from the settings
// table (bypassing the cache), for before/after comparisons.
func (e *testEnv) smtpSettingsSnapshot() map[string]string {
	e.t.Helper()
	all, err := e.st.Read().SettingAll(context.Background())
	if err != nil {
		e.t.Fatal(err)
	}
	m := map[string]string{}
	for k, v := range all {
		if strings.HasPrefix(k, "smtp.") {
			m[k] = v
		}
	}
	return m
}

// TestSMTPSeedFromConfig: a fresh database seeds every smtp.* key (and the
// feature toggle) from the config file, sealing the password.
func TestSMTPSeedFromConfig(t *testing.T) {
	e := newTestEnvWith(t, seedableSMTPConfig)
	ctx := context.Background()

	if err := e.handler.SeedSMTPFromConfig(ctx); err != nil {
		t.Fatalf("seed: %v", err)
	}

	want := map[string]string{
		settings.SMTPHost:     "smtp.cfg.local",
		settings.SMTPPort:     "2525",
		settings.SMTPUsername: "u",
		settings.SMTPFrom:     "n@cfg.local",
		settings.SMTPTLSMode:  "none",
	}
	for key, w := range want {
		got, fromDB := e.handler.settings.Lookup(key)
		if !fromDB {
			t.Fatalf("%s not seeded into the database", key)
		}
		if got != w {
			t.Fatalf("%s = %q, want %q", key, got, w)
		}
	}

	if _, fromDB := e.handler.settings.Lookup(settings.FeatureSMTP); !fromDB {
		t.Fatal("feature.smtp not seeded")
	}
	if !e.handler.settings.Bool(settings.FeatureSMTP, false) {
		t.Fatal("feature.smtp seeded but not true")
	}

	raw, fromDB := e.handler.settings.Lookup(settings.SMTPPassword)
	if !fromDB {
		t.Fatal("smtp.password not seeded")
	}
	if !strings.HasPrefix(raw, smtpEncPrefix) {
		t.Fatalf("stored password %q lacks the %q prefix", raw, smtpEncPrefix)
	}
	if strings.Contains(raw, "secretpw") {
		t.Fatalf("stored password contains the plaintext: %q", raw)
	}

	cfg := e.handler.smtpRuntimeConfig()
	if cfg.Password != "secretpw" {
		t.Fatalf("runtime password = %q, want the decrypted %q", cfg.Password, "secretpw")
	}
	if cfg.Host != "smtp.cfg.local" || cfg.Port != 2525 || cfg.Username != "u" ||
		cfg.From != "n@cfg.local" || cfg.TLSMode != "none" || !cfg.Enabled {
		t.Fatalf("runtime config mismatch: %+v", cfg)
	}
}

// TestSMTPSeedIsOnceOnly: once seeded the database is authoritative — a
// second seed call must not overwrite an admin's change.
func TestSMTPSeedIsOnceOnly(t *testing.T) {
	e := newTestEnvWith(t, seedableSMTPConfig)
	ctx := context.Background()

	if err := e.handler.SeedSMTPFromConfig(ctx); err != nil {
		t.Fatalf("first seed: %v", err)
	}
	if err := e.handler.settings.SetString(ctx, settings.SMTPHost, "changed.local"); err != nil {
		t.Fatal(err)
	}
	if err := e.handler.SeedSMTPFromConfig(ctx); err != nil {
		t.Fatalf("second seed: %v", err)
	}
	if got, _ := e.handler.settings.Lookup(settings.SMTPHost); got != "changed.local" {
		t.Fatalf("re-seed overwrote the admin's host: got %q, want %q", got, "changed.local")
	}
}

// TestSMTPSeedNoopWhenAnyKeyExists: the presence of ANY smtp.* key in the
// database makes seeding a complete no-op, even for keys that are absent.
func TestSMTPSeedNoopWhenAnyKeyExists(t *testing.T) {
	e := newTestEnvWith(t, seedableSMTPConfig)
	ctx := context.Background()

	if err := e.handler.settings.SetString(ctx, settings.SMTPPort, "1025"); err != nil {
		t.Fatal(err)
	}
	if err := e.handler.SeedSMTPFromConfig(ctx); err != nil {
		t.Fatalf("seed: %v", err)
	}
	for _, key := range []string{
		settings.SMTPHost, settings.SMTPUsername, settings.SMTPPassword,
		settings.SMTPFrom, settings.SMTPTLSMode, settings.FeatureSMTP,
	} {
		if _, fromDB := e.handler.settings.Lookup(key); fromDB {
			t.Fatalf("%s was seeded despite smtp.port already existing", key)
		}
	}
	if got, _ := e.handler.settings.Lookup(settings.SMTPPort); got != "1025" {
		t.Fatalf("pre-existing smtp.port changed to %q", got)
	}
}

// TestSMTPSeedNothingConfigured: an empty/disabled [smtp] section writes no
// settings at all.
func TestSMTPSeedNothingConfigured(t *testing.T) {
	e := newTestEnv(t) // config.Default(): SMTP disabled, no host
	if err := e.handler.SeedSMTPFromConfig(context.Background()); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if snap := e.smtpSettingsSnapshot(); len(snap) != 0 {
		t.Fatalf("empty config seeded keys: %v", snap)
	}
	if _, fromDB := e.handler.settings.Lookup(settings.FeatureSMTP); fromDB {
		t.Fatal("empty config seeded feature.smtp")
	}
}

// validSMTPSaveForm returns a complete, valid /admin/smtp form.
func validSMTPSaveForm(csrf string) url.Values {
	return url.Values{
		"csrf":     {csrf},
		"host":     {"mail.example.test"},
		"port":     {"2525"},
		"username": {"mailer"},
		"password": {""},
		"from":     {"noreply@example.test"},
		"tls_mode": {"none"},
	}
}

// TestAdminSMTPSavePersistsAndSealsPassword: a full save lands in settings,
// the password is stored sealed, and the plaintext never appears in the
// settings table, the audit log, or the rendered admin page.
func TestAdminSMTPSavePersistsAndSealsPassword(t *testing.T) {
	e := newTestEnv(t)
	e.login(adminEmail, adminPass)
	token := e.csrf()
	ctx := context.Background()
	const pw = "sup3r-secret-smtp-pw"

	form := validSMTPSaveForm(token)
	form.Set("password", pw)
	resp := e.postForm("/admin/smtp", form)
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/admin/settings" {
		t.Fatalf("save status %d loc %q", resp.StatusCode, resp.Header.Get("Location"))
	}

	want := map[string]string{
		settings.SMTPHost:     "mail.example.test",
		settings.SMTPPort:     "2525",
		settings.SMTPUsername: "mailer",
		settings.SMTPFrom:     "noreply@example.test",
		settings.SMTPTLSMode:  "none",
	}
	for key, w := range want {
		if got, fromDB := e.handler.settings.Lookup(key); !fromDB || got != w {
			t.Fatalf("%s = %q (fromDB=%v), want %q", key, got, fromDB, w)
		}
	}

	raw, fromDB := e.handler.settings.Lookup(settings.SMTPPassword)
	if !fromDB || !strings.HasPrefix(raw, smtpEncPrefix) {
		t.Fatalf("stored password %q (fromDB=%v): want sealed with %q prefix", raw, fromDB, smtpEncPrefix)
	}
	if got := e.handler.smtpRuntimeConfig().Password; got != pw {
		t.Fatalf("runtime password = %q, want round-tripped %q", got, pw)
	}

	// Plaintext must not appear anywhere in the settings table.
	all, err := e.st.Read().SettingAll(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range all {
		if strings.Contains(v, pw) {
			t.Fatalf("settings table leaks the plaintext password in %s", k)
		}
	}

	// The audit trail records the change, but never the secret.
	rows, err := e.st.Read().AuditPage(ctx, store.AuditFilter{Action: audit.SMTPChange, Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) == 0 {
		t.Fatal("expected an smtp.change audit row")
	}
	for _, r := range rows {
		if strings.Contains(r.Detail, pw) {
			t.Fatalf("audit detail leaks the password: %q", r.Detail)
		}
	}
	if !strings.Contains(rows[0].Detail, "password updated") {
		t.Fatalf("audit detail should say the password changed: %q", rows[0].Detail)
	}

	// The settings page never echoes the password; the input renders empty.
	_, body := e.get("/admin/settings")
	if strings.Contains(body, pw) {
		t.Fatal("admin settings page leaks the SMTP password")
	}
	if !strings.Contains(body, `<input type="password" name="password" value="" autocomplete="new-password">`) {
		t.Fatal("password input must render with an empty value")
	}
}

// TestAdminSMTPSavePasswordKeepAndClear: an empty password field keeps the
// stored secret byte-for-byte; clear_password removes it, and the config-file
// fallback must NOT resurrect it once the database owns the key.
func TestAdminSMTPSavePasswordKeepAndClear(t *testing.T) {
	e := newTestEnvWith(t, func(c *config.Config) {
		c.SMTP.Password = "config-fallback-pw"
	})
	e.login(adminEmail, adminPass)
	token := e.csrf()
	const pw = "first-secret"

	form := validSMTPSaveForm(token)
	form.Set("password", pw)
	if resp := e.postForm("/admin/smtp", form); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("initial save status %d", resp.StatusCode)
	}
	raw1, fromDB := e.handler.settings.Lookup(settings.SMTPPassword)
	if !fromDB || !strings.HasPrefix(raw1, smtpEncPrefix) {
		t.Fatalf("precondition: sealed password not stored (%q)", raw1)
	}

	// Empty password field: stored value unchanged (identical ciphertext, so
	// it was not even re-encrypted).
	if resp := e.postForm("/admin/smtp", validSMTPSaveForm(token)); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("keep save status %d", resp.StatusCode)
	}
	if raw2, _ := e.handler.settings.Lookup(settings.SMTPPassword); raw2 != raw1 {
		t.Fatalf("empty password field changed the stored value:\nbefore %q\nafter  %q", raw1, raw2)
	}
	if got := e.handler.smtpRuntimeConfig().Password; got != pw {
		t.Fatalf("runtime password after keep = %q, want %q", got, pw)
	}

	// clear_password=1: stored value becomes "", and the runtime config uses
	// it — not the config file's password.
	form = validSMTPSaveForm(token)
	form.Set("clear_password", "1")
	if resp := e.postForm("/admin/smtp", form); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("clear save status %d", resp.StatusCode)
	}
	raw3, fromDB := e.handler.settings.Lookup(settings.SMTPPassword)
	if !fromDB || raw3 != "" {
		t.Fatalf("cleared password stored as %q (fromDB=%v), want empty", raw3, fromDB)
	}
	if got := e.handler.smtpRuntimeConfig().Password; got != "" {
		t.Fatalf("cleared password resurrected as %q (config fallback must not apply)", got)
	}
}

// TestAdminSMTPSaveValidation: each invalid field flashes an error and leaves
// every smtp.* setting untouched.
func TestAdminSMTPSaveValidation(t *testing.T) {
	e := newTestEnv(t)
	e.login(adminEmail, adminPass)
	token := e.csrf()

	// Establish a known-good baseline first.
	if resp := e.postForm("/admin/smtp", validSMTPSaveForm(token)); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("baseline save status %d", resp.StatusCode)
	}
	e.get("/admin/settings") // consume the baseline's flash
	before := e.smtpSettingsSnapshot()

	cases := []struct {
		name, field, value, wantFlash string
	}{
		{"port zero", "port", "0", "SMTP port must be a number between 1 and 65535."},
		{"port too high", "port", "70000", "SMTP port must be a number between 1 and 65535."},
		{"port not a number", "port", "abc", "SMTP port must be a number between 1 and 65535."},
		{"tls mode junk", "tls_mode", "junk", "TLS mode must be starttls, tls or none."},
		{"from without at", "from", "noreply.example.test", "From address must be a plain email address."},
		{"host with space", "host", "bad host.example", "SMTP host must be a plain host name without spaces."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			form := validSMTPSaveForm(token)
			form.Set(tc.field, tc.value)
			resp := e.postForm("/admin/smtp", form)
			if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/admin/settings" {
				t.Fatalf("status %d loc %q", resp.StatusCode, resp.Header.Get("Location"))
			}
			_, body := e.get("/admin/settings")
			if !strings.Contains(body, tc.wantFlash) {
				t.Fatalf("flash %q missing from page", tc.wantFlash)
			}
			if after := e.smtpSettingsSnapshot(); !maps.Equal(before, after) {
				t.Fatalf("invalid form modified settings:\nbefore %v\nafter  %v", before, after)
			}
		})
	}
}

// TestAdminSMTPEndpointsRequireAdmin: both SMTP POST endpoints are admin-only
// and redirect anonymous requests to the login page.
func TestAdminSMTPEndpointsRequireAdmin(t *testing.T) {
	e := newTestEnv(t)
	paths := []string{"/admin/smtp", "/admin/smtp/test"}

	// Unauthenticated: redirected to /login.
	for _, p := range paths {
		resp := e.postFormAs(e.freshClient(), p, url.Values{})
		if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/login" {
			t.Fatalf("anonymous POST %s: status %d loc %q, want 303 /login",
				p, resp.StatusCode, resp.Header.Get("Location"))
		}
	}

	// Authenticated non-admin (valid CSRF, so it is the IsAdmin check that
	// refuses): 403.
	e.login(userEmail, userPass)
	token := e.csrf()
	for _, p := range paths {
		form := validSMTPSaveForm(token)
		form.Set("to", "x@y.test")
		resp := e.postForm(p, form)
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("non-admin POST %s: status %d, want 403", p, resp.StatusCode)
		}
	}
	if snap := e.smtpSettingsSnapshot(); len(snap) != 0 {
		t.Fatalf("non-admin POST wrote settings: %v", snap)
	}
}

// smtpTestEnv builds an env whose SMTP feature is enabled via the config
// defaults with a capturing fake mailer, logged in as the admin.
func smtpTestEnv(t *testing.T) (*testEnv, *fakeSender, string) {
	t.Helper()
	e := newTestEnvWith(t, func(c *config.Config) {
		c.SMTP.Enabled = true
		c.SMTP.Host = "smtp.test.local"
		c.SMTP.From = "noplin@test.local"
	})
	fake := &fakeSender{}
	e.handler.mailer = fake
	e.login(adminEmail, adminPass)
	return e, fake, e.csrf()
}

// TestAdminSMTPTestEmailSent: the diagnostic email goes to the given address,
// carries the server version in the body and the app name in the subject, and
// the admin sees a success flash.
func TestAdminSMTPTestEmailSent(t *testing.T) {
	e, fake, token := smtpTestEnv(t)
	e.handler.SetVersion("9.9.9-test")

	resp := e.postForm("/admin/smtp/test", url.Values{"csrf": {token}, "to": {"admin@somewhere.test"}})
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/admin/settings" {
		t.Fatalf("test send status %d loc %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	_, body := e.get("/admin/settings")
	if !strings.Contains(body, "Test email sent to admin@somewhere.test") {
		t.Fatalf("success flash missing from page:\n%s", body)
	}

	sends := fake.getSends()
	if len(sends) != 1 {
		t.Fatalf("captured %d sends, want 1", len(sends))
	}
	if sends[0].to != "admin@somewhere.test" {
		t.Fatalf("sent to %q, want admin@somewhere.test", sends[0].to)
	}
	if !strings.Contains(sends[0].body, "9.9.9-test") {
		t.Fatalf("body missing the server version:\n%s", sends[0].body)
	}
	if !strings.Contains(sends[0].subject, "Noplin") {
		t.Fatalf("subject missing the app name: %q", sends[0].subject)
	}
}

// TestAdminSMTPTestInvalidRecipient: malformed recipients — including a
// CR/LF header-injection attempt — flash an error and never reach the mailer.
func TestAdminSMTPTestInvalidRecipient(t *testing.T) {
	e, fake, token := smtpTestEnv(t)

	for _, to := range []string{
		"no-at-sign",
		"two words@x.y",
		"a@b.c\r\nBcc:evil@x.y", // sent URL-encoded as %0d%0a by the form encoding
	} {
		resp := e.postForm("/admin/smtp/test", url.Values{"csrf": {token}, "to": {to}})
		if resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("to=%q: status %d", to, resp.StatusCode)
		}
		_, body := e.get("/admin/settings")
		if !strings.Contains(body, "Enter a valid recipient email address.") {
			t.Fatalf("to=%q: error flash missing", to)
		}
	}
	if n := len(fake.getSends()); n != 0 {
		t.Fatalf("invalid recipients caused %d sends, want 0", n)
	}
}

// TestAdminSMTPTestUnconfigured: with no host configured the test send is
// refused with an explanation, and nothing is sent.
func TestAdminSMTPTestUnconfigured(t *testing.T) {
	e := newTestEnv(t) // SMTP disabled and hostless by default
	fake := &fakeSender{}
	e.handler.mailer = fake
	e.login(adminEmail, adminPass)
	token := e.csrf()

	resp := e.postForm("/admin/smtp/test", url.Values{"csrf": {token}, "to": {"admin@somewhere.test"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("status %d", resp.StatusCode)
	}
	_, body := e.get("/admin/settings")
	if !strings.Contains(body, "SMTP is not configured") {
		t.Fatal("expected the unconfigured explanation flash")
	}
	if n := len(fake.getSends()); n != 0 {
		t.Fatalf("unconfigured SMTP sent %d emails, want 0", n)
	}
}

// TestAdminSMTPTestRateLimited: the per-admin limiter eventually refuses test
// sends with a "Too many" flash, and refusals do not reach the mailer.
func TestAdminSMTPTestRateLimited(t *testing.T) {
	e, fake, token := smtpTestEnv(t)

	form := url.Values{"csrf": {token}, "to": {"admin@somewhere.test"}}
	for i := 0; i < 25; i++ {
		if resp := e.postForm("/admin/smtp/test", form); resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("request %d: status %d", i, resp.StatusCode)
		}
	}
	sent := len(fake.getSends())
	if sent == 0 || sent >= 25 {
		t.Fatalf("after 25 requests %d emails were sent; the limiter never tripped", sent)
	}
	_, body := e.get("/admin/settings")
	if !strings.Contains(body, "Too many test emails") {
		t.Fatal("expected the rate-limit flash after the limiter tripped")
	}

	// Once tripped, further requests must not send.
	for i := 0; i < 3; i++ {
		e.postForm("/admin/smtp/test", form)
	}
	if n := len(fake.getSends()); n != sent {
		t.Fatalf("rate-limited requests still sent email: %d -> %d", sent, n)
	}
}

// TestAdminSMTPTestJSONSuccess: the admin page's fetch (Accept: json, no
// override fields) gets a 200 JSON ok verdict instead of a redirect.
func TestAdminSMTPTestJSONSuccess(t *testing.T) {
	e, fake, token := smtpTestEnv(t)

	resp, body := e.postFormJSON("/admin/smtp/test", url.Values{"csrf": {token}, "to": {"admin@somewhere.test"}})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Fatalf("Content-Type = %q", ct)
	}
	var res struct {
		OK      bool   `json:"ok"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal([]byte(body), &res); err != nil {
		t.Fatalf("bad JSON %q: %v", body, err)
	}
	if !res.OK || !strings.Contains(res.Message, "Test email sent to admin@somewhere.test") {
		t.Fatalf("verdict = %+v", res)
	}
	if n := len(fake.getSends()); n != 1 {
		t.Fatalf("captured %d sends, want 1", n)
	}
}

// TestAdminSMTPTestJSONFailureDiagnosis: a staged SMTP failure comes back as
// a friendly classified message plus the raw detail and the failing stage.
func TestAdminSMTPTestJSONFailureDiagnosis(t *testing.T) {
	e, fake, token := smtpTestEnv(t)
	fake.err = &email.SendError{Stage: email.StageAuth, Err: &textproto.Error{Code: 535, Msg: "5.7.8 authentication failed"}}

	resp, body := e.postFormJSON("/admin/smtp/test", url.Values{"csrf": {token}, "to": {"admin@somewhere.test"}})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d, want 200", resp.StatusCode)
	}
	var res struct {
		OK      bool   `json:"ok"`
		Message string `json:"message"`
		Detail  string `json:"detail"`
		Stage   string `json:"stage"`
	}
	if err := json.Unmarshal([]byte(body), &res); err != nil {
		t.Fatalf("bad JSON %q: %v", body, err)
	}
	if res.OK {
		t.Fatal("verdict ok despite failure")
	}
	if !strings.Contains(res.Message, "Authentication failed") {
		t.Fatalf("message = %q, want the auth diagnosis", res.Message)
	}
	if res.Stage != "auth" || !strings.Contains(res.Detail, "535") {
		t.Fatalf("stage = %q detail = %q", res.Stage, res.Detail)
	}
}

// TestAdminSMTPTestOverrideUsesFormValues: when the fetch posts the settings
// form's fields alongside the recipient, the test uses THOSE values (not the
// saved settings), and a blank password falls back to the stored one.
func TestAdminSMTPTestOverrideUsesFormValues(t *testing.T) {
	e, _, token := smtpTestEnv(t)

	// Save a password so the blank-password fallback has something stored.
	resp := e.postForm("/admin/smtp", url.Values{
		"csrf": {token}, "host": {"smtp.test.local"}, "port": {"587"},
		"tls_mode": {"starttls"}, "username": {"saveduser"},
		"password": {"stored-secret"}, "from": {"noplin@test.local"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("save status %d", resp.StatusCode)
	}

	var got email.Config
	e.handler.smtpTestSend = func(cfg email.Config, to, appName, version string) error {
		got = cfg
		return nil
	}

	_, body := e.postFormJSON("/admin/smtp/test", url.Values{
		"csrf": {token}, "to": {"admin@somewhere.test"},
		"host": {"other.host.local"}, "port": {"465"}, "tls_mode": {"tls"},
		"username": {"formuser"}, "password": {""}, "from": {"form@test.local"},
	})
	var res struct {
		OK bool `json:"ok"`
	}
	if err := json.Unmarshal([]byte(body), &res); err != nil || !res.OK {
		t.Fatalf("verdict = %q (err %v)", body, err)
	}
	if got.Host != "other.host.local" || got.Port != 465 || got.TLSMode != "tls" ||
		got.Username != "formuser" || got.From != "form@test.local" {
		t.Fatalf("override config = %+v, want the posted form values", got)
	}
	if got.Password != "stored-secret" {
		t.Fatalf("blank posted password used %q, want the stored one", got.Password)
	}

	// A posted password wins over the stored one.
	_, _ = e.postFormJSON("/admin/smtp/test", url.Values{
		"csrf": {token}, "to": {"admin@somewhere.test"},
		"host": {"other.host.local"}, "port": {"465"}, "tls_mode": {"tls"},
		"username": {"formuser"}, "password": {"typed-secret"}, "from": {"form@test.local"},
	})
	if got.Password != "typed-secret" {
		t.Fatalf("typed password ignored, got %q", got.Password)
	}
}

// TestFormatMB pins the byte->MB rendering used by the admin quota form.
func TestFormatMB(t *testing.T) {
	cases := []struct {
		in   int64
		want string
	}{
		{0, "0"},
		{104857600, "100"},
		{1572864, "1.5"},
		{5 << 30, "5120"},
	}
	for _, tc := range cases {
		if got := formatMB(tc.in); got != tc.want {
			t.Errorf("formatMB(%d) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestParseMB pins the MB->byte parsing used by the admin quota form.
func TestParseMB(t *testing.T) {
	good := []struct {
		in   string
		want int64
	}{
		{"100", 104857600},
		{"1.5", 1572864},
		{"0", 0},
	}
	for _, tc := range good {
		got, err := parseMB(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("parseMB(%q) = %d, %v; want %d, nil", tc.in, got, err, tc.want)
		}
	}
	for _, in := range []string{"-1", "-0.5", "abc", ""} {
		if got, err := parseMB(in); err == nil {
			t.Errorf("parseMB(%q) = %d, nil; want an error", in, got)
		}
	}
}

// TestAdminQuotaSetInMB: the admin form takes MB, the stored setting stays in
// bytes, and the settings page renders MB (never the raw byte count).
// TestAdminUserQuotaSetInMB: the per-user quota on the users page is entered
// and displayed in MB (1 MB = 1048576 bytes) while storage stays in bytes.
func TestAdminUserQuotaSetInMB(t *testing.T) {
	e := newTestEnv(t)
	e.login(adminEmail, adminPass)
	token := e.csrf()

	resp := e.postForm("/admin/users/"+e.userID+"/quota",
		url.Values{"csrf": {token}, "max_total_size_mb": {"1.5"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("quota set status %d", resp.StatusCode)
	}
	u, err := e.st.Read().UserByID(context.Background(), e.userID)
	if err != nil || u == nil {
		t.Fatalf("user lookup: %v", err)
	}
	if u.MaxTotalSize != 1572864 {
		t.Fatalf("stored quota = %d bytes, want 1572864 (1.5 MB)", u.MaxTotalSize)
	}

	e.get("/admin/users") // consume the flash
	_, body := e.get("/admin/users")
	if !strings.Contains(body, `name="max_total_size_mb"`) || !strings.Contains(body, `value="1.5"`) {
		t.Fatalf("users page should offer the quota input in MB:\n%s", body)
	}
	if strings.Contains(body, "1572864") || strings.Contains(body, " bytes") {
		t.Fatal("users page shows raw byte counts instead of MB")
	}

	// Invalid value: error flash, stored quota unchanged.
	resp = e.postForm("/admin/users/"+e.userID+"/quota",
		url.Values{"csrf": {token}, "max_total_size_mb": {"-3"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("invalid quota status %d", resp.StatusCode)
	}
	_, body = e.get("/admin/users")
	if !strings.Contains(body, "Quota must be a non-negative number of MB") {
		t.Fatal("expected the MB validation flash")
	}
	if u, _ := e.st.Read().UserByID(context.Background(), e.userID); u.MaxTotalSize != 1572864 {
		t.Fatalf("invalid input changed the quota to %d", u.MaxTotalSize)
	}
}

func TestAdminQuotaSetInMB(t *testing.T) {
	e := newTestEnv(t)
	e.login(adminEmail, adminPass)
	token := e.csrf()

	resp := e.postForm("/admin/settings/quota.default_max_total_size",
		url.Values{"csrf": {token}, "value": {"100"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("quota set status %d", resp.StatusCode)
	}
	if got, fromDB := e.handler.settings.Lookup(settings.QuotaDefaultMaxTotalSize); !fromDB || got != "104857600" {
		t.Fatalf("stored quota = %q (fromDB=%v), want 104857600 bytes", got, fromDB)
	}

	// First GET consumes the flash (which legitimately names the byte count);
	// the page itself must then speak MB only.
	e.get("/admin/settings")
	_, body := e.get("/admin/settings")
	if !strings.Contains(body, `name="value" min="0" step="any" value="100"`) {
		t.Fatalf("quota input should show 100 (MB):\n%s", body)
	}
	if !strings.Contains(body, "Default per-user quota (MB)") {
		t.Fatal("quota form lost its MB labeling")
	}
	if strings.Contains(body, "104857600") {
		t.Fatal("settings page shows the raw byte count instead of MB")
	}

	// Invalid MB value: flash an error, keep the stored setting.
	resp = e.postForm("/admin/settings/quota.default_max_total_size",
		url.Values{"csrf": {token}, "value": {"-5"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("invalid quota status %d", resp.StatusCode)
	}
	_, body = e.get("/admin/settings")
	if !strings.Contains(body, "Quota must be a non-negative number of MB") {
		t.Fatal("expected the invalid-quota flash")
	}
	if got, _ := e.handler.settings.Lookup(settings.QuotaDefaultMaxTotalSize); got != "104857600" {
		t.Fatalf("invalid value modified the stored quota: %q", got)
	}
}
