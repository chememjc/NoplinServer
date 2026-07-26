package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDefaultsAreValid(t *testing.T) {
	cfg := Default()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("default config invalid: %v", err)
	}
	if cfg.Backup.Dir != "" {
		t.Fatalf("backup dir should default empty before Load fills it")
	}
}

func TestLoadFileAndDerivedBackupDir(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	body := `
listen = "127.0.0.1:9999"
base_url = "https://notes.example.com"
data_dir = "/var/lib/noplin"
[backup]
interval = "6h"
retain = 3
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != "127.0.0.1:9999" {
		t.Errorf("listen = %q", cfg.Listen)
	}
	if cfg.Backup.Dir != "/var/lib/noplin/backups" {
		t.Errorf("backup dir = %q, want derived from data_dir", cfg.Backup.Dir)
	}
	if d, _ := cfg.BackupInterval(); d.Hours() != 6 {
		t.Errorf("interval = %v", d)
	}
	if cfg.SessionTTLHours != 12 {
		t.Errorf("defaults must survive partial file, session ttl = %d", cfg.SessionTTLHours)
	}
}

func TestEnvOverrides(t *testing.T) {
	t.Setenv("NOPLIN_LISTEN", "127.0.0.1:1234")
	t.Setenv("NOPLIN_BACKUP_RETAIN", "5")
	t.Setenv("NOPLIN_WEB_ENABLED", "false")
	cfg, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != "127.0.0.1:1234" || cfg.Backup.Retain != 5 || cfg.Web.Enabled {
		t.Errorf("env overrides not applied: %+v", cfg)
	}
}

func TestLoadSMTPAndTwoFA(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	body := `
base_url = "https://notes.example.com"
secret_key = "s3cr3t"
[twofa]
enabled = true
issuer = "Example Notes"
[smtp]
enabled = true
host = "smtp.example.com"
port = 465
username = "mailer"
password = "pw"
from = "noreply@example.com"
tls_mode = "tls"
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.SMTP.Enabled || cfg.SMTP.Host != "smtp.example.com" || cfg.SMTP.Port != 465 ||
		cfg.SMTP.From != "noreply@example.com" || cfg.SMTP.TLSMode != "tls" {
		t.Fatalf("smtp not parsed: %+v", cfg.SMTP)
	}
	if cfg.SecretKey != "s3cr3t" {
		t.Fatalf("secret_key = %q", cfg.SecretKey)
	}
	if !cfg.TwoFA.Enabled || cfg.TwoFA.Issuer != "Example Notes" {
		t.Fatalf("twofa not parsed: %+v", cfg.TwoFA)
	}
}

func TestSMTPEnvOverridesAndValidation(t *testing.T) {
	t.Setenv("NOPLIN_SMTP_ENABLED", "true")
	t.Setenv("NOPLIN_SMTP_HOST", "mail.local")
	t.Setenv("NOPLIN_SMTP_PORT", "587")
	t.Setenv("NOPLIN_SMTP_FROM", "bot@mail.local")
	t.Setenv("NOPLIN_SMTP_TLS_MODE", "starttls")
	t.Setenv("NOPLIN_TWOFA_ISSUER", "EnvIssuer")
	cfg, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.SMTP.Enabled || cfg.SMTP.Host != "mail.local" || cfg.SMTP.Port != 587 ||
		cfg.SMTP.From != "bot@mail.local" || cfg.SMTP.TLSMode != "starttls" {
		t.Fatalf("smtp env overrides not applied: %+v", cfg.SMTP)
	}
	if cfg.TwoFA.Issuer != "EnvIssuer" {
		t.Fatalf("twofa issuer env override not applied: %q", cfg.TwoFA.Issuer)
	}

	// Enabling SMTP without a host must fail validation.
	bad := Default()
	bad.SMTP.Enabled = true
	bad.SMTP.From = "x@y.z"
	if err := bad.Validate(); err == nil {
		t.Fatal("smtp.enabled without host should fail validation")
	}
	// Bad tls_mode must fail.
	bad2 := Default()
	bad2.SMTP.Enabled = true
	bad2.SMTP.Host = "h"
	bad2.SMTP.From = "f@x"
	bad2.SMTP.Port = 25
	bad2.SMTP.TLSMode = "bogus"
	if err := bad2.Validate(); err == nil {
		t.Fatal("bad smtp.tls_mode should fail validation")
	}
}

func TestValidateRejectsBadValues(t *testing.T) {
	for name, mutate := range map[string]func(*Config){
		"bad base_url":  func(c *Config) { c.BaseURL = "notaurl" },
		"bad env":       func(c *Config) { c.Env = "staging" },
		"bad log level": func(c *Config) { c.LogLevel = "verbose" },
		"zero ttl":      func(c *Config) { c.SessionTTLHours = 0 },
		"bad interval":  func(c *Config) { c.Backup.Interval = "yearly" },
	} {
		cfg := Default()
		mutate(&cfg)
		if err := cfg.Validate(); err == nil {
			t.Errorf("%s: expected validation error", name)
		}
	}
}

func TestLoadPhase11Sections(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	body := `
base_url = "https://notes.example.com"
[features]
publishing = false
folder_sharing = false
web_jex_import = false
[metrics]
enabled = true
listen = "127.0.0.1:9200"
token = "abc"
[quota]
default_max_total_size = 1048576
[setup]
require_wizard = true
[security]
trusted_proxies = ["10.0.0.0/8", "192.168.0.0/16"]
trusted_proxy_count = 2
login_max_attempts = 50
login_window = "30m"
max_web_request_size = 8388608
[jex]
max_import_bytes = 52428800
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Features.Publishing || cfg.Features.FolderSharing || cfg.Features.WebJEXImport {
		t.Errorf("features not parsed: %+v", cfg.Features)
	}
	if !cfg.Metrics.Enabled || cfg.Metrics.Listen != "127.0.0.1:9200" || cfg.Metrics.Token != "abc" {
		t.Errorf("metrics not parsed: %+v", cfg.Metrics)
	}
	if cfg.Quota.DefaultMaxTotalSize != 1048576 {
		t.Errorf("quota not parsed: %d", cfg.Quota.DefaultMaxTotalSize)
	}
	if !cfg.Setup.RequireWizard {
		t.Errorf("setup not parsed")
	}
	if len(cfg.Security.TrustedProxies) != 2 || cfg.Security.TrustedProxyCount != 2 ||
		cfg.Security.LoginMaxAttempts != 50 || cfg.Security.MaxWebRequestSize != 8388608 {
		t.Errorf("security not parsed: %+v", cfg.Security)
	}
	if w, _ := cfg.LoginWindow(); w.Minutes() != 30 {
		t.Errorf("login_window = %v", w)
	}
	if cfg.JEX.MaxImportBytes != 52428800 {
		t.Errorf("jex not parsed: %d", cfg.JEX.MaxImportBytes)
	}
}

func TestValidateRejectsPhase11BadValues(t *testing.T) {
	for name, mutate := range map[string]func(*Config){
		"insecure cookies in prod": func(c *Config) { c.Env = "prod"; c.Web.SecureCookies = false },
		"zero login attempts":      func(c *Config) { c.Security.LoginMaxAttempts = 0 },
		"bad login window":         func(c *Config) { c.Security.LoginWindow = "soon" },
		"zero web request size":    func(c *Config) { c.Security.MaxWebRequestSize = 0 },
		"zero jex import bytes":    func(c *Config) { c.JEX.MaxImportBytes = 0 },
		"bad trusted proxy cidr":   func(c *Config) { c.Security.TrustedProxies = []string{"not-a-cidr"} },
	} {
		cfg := Default()
		mutate(&cfg)
		if err := cfg.Validate(); err == nil {
			t.Errorf("%s: expected validation error", name)
		}
	}
}

func TestEnvOverridesPhase11(t *testing.T) {
	t.Setenv("NOPLIN_METRICS_ENABLED", "true")
	t.Setenv("NOPLIN_QUOTA_DEFAULT_MAX_TOTAL_SIZE", "999")
	t.Setenv("NOPLIN_SECURITY_LOGIN_MAX_ATTEMPTS", "7")
	t.Setenv("NOPLIN_JEX_MAX_IMPORT_BYTES", "123")
	cfg, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Metrics.Enabled || cfg.Quota.DefaultMaxTotalSize != 999 ||
		cfg.Security.LoginMaxAttempts != 7 || cfg.JEX.MaxImportBytes != 123 {
		t.Errorf("phase 11 env overrides not applied: %+v", cfg)
	}
}

func TestDBPasswordEnvOverrides(t *testing.T) {
	t.Setenv("NOPLIN_DB_DRIVER", "postgres")
	t.Setenv("NOPLIN_DB_DSN", "postgres://noplin@db:5432/noplin?sslmode=disable")
	t.Setenv("NOPLIN_DB_MAX_CONNS", "5")
	t.Setenv("NOPLIN_DB_PASSWORD", "s3cret")
	cfg, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DB.Password != "s3cret" {
		t.Errorf("db.password env override not applied: %+v", cfg.DB)
	}

	t.Setenv("NOPLIN_DB_PASSWORD", "")
	t.Setenv("NOPLIN_DB_PASSWORD_FILE", "/run/secrets/db_password")
	cfg2, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg2.DB.PasswordFile != "/run/secrets/db_password" {
		t.Errorf("db.password_file env override not applied: %+v", cfg2.DB)
	}
	if cfg2.DB.Password != "" {
		t.Errorf("db.password should be empty when only password_file is set: %+v", cfg2.DB)
	}
}

func TestValidateDBPassword(t *testing.T) {
	validPostgres := func() Config {
		cfg := Default()
		cfg.DB.Driver = "postgres"
		cfg.DB.DSN = "postgres://noplin@db:5432/noplin?sslmode=disable"
		cfg.DB.MaxConns = 5
		return cfg
	}

	// (a) postgres + both password and password_file set is rejected.
	both := validPostgres()
	both.DB.Password = "pw"
	both.DB.PasswordFile = "/run/secrets/db_password"
	if err := both.Validate(); err == nil {
		t.Error("db.password and db.password_file both set should fail validation")
	}

	// (b) sqlite + password is rejected (sqlite has no password).
	sqlitePassword := Default()
	sqlitePassword.DB.Driver = "sqlite"
	sqlitePassword.DB.Password = "pw"
	if err := sqlitePassword.Validate(); err == nil {
		t.Error("sqlite with db.password should fail validation")
	}

	// (c) sqlite + password_file is rejected.
	sqlitePasswordFile := Default()
	sqlitePasswordFile.DB.Driver = "sqlite"
	sqlitePasswordFile.DB.PasswordFile = "/run/secrets/db_password"
	if err := sqlitePasswordFile.Validate(); err == nil {
		t.Error("sqlite with db.password_file should fail validation")
	}

	// (d) postgres + password_file only passes validation.
	postgresPasswordFile := validPostgres()
	postgresPasswordFile.DB.PasswordFile = "/run/secrets/db_password"
	if err := postgresPasswordFile.Validate(); err != nil {
		t.Errorf("postgres with only db.password_file should validate: %v", err)
	}
}

func TestLoadDBPasswordFileTOML(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	body := `
base_url = "https://notes.example.com"
[db]
driver = "postgres"
dsn = "postgres://noplin@db:5432/noplin?sslmode=disable"
max_conns = 5
password_file = "/run/secrets/x"
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DB.PasswordFile != "/run/secrets/x" {
		t.Errorf("db.password_file = %q, want /run/secrets/x", cfg.DB.PasswordFile)
	}
	if cfg.DB.Password != "" {
		t.Errorf("db.password should be empty, got %q", cfg.DB.Password)
	}
}

func TestListenerTimeoutDefaults(t *testing.T) {
	c := Default()
	tm, err := c.ListenerTimeouts()
	if err != nil {
		t.Fatal(err)
	}
	// Every knob that bounds a connection must be non-zero by default: these
	// are what stop slow-body and idle-keep-alive exhaustion when the app port
	// is reachable without the reverse proxy in front of it.
	if tm.ReadHeader <= 0 || tm.Read <= 0 || tm.Write <= 0 || tm.Idle <= 0 {
		t.Fatalf("default timeouts must all be set: %+v", tm)
	}
	if tm.MaxHeaderBytes <= 0 {
		t.Fatalf("max_header_bytes = %d, want positive", tm.MaxHeaderBytes)
	}
	if tm.MaxConns <= 0 {
		t.Fatalf("max_conns = %d, want positive", tm.MaxConns)
	}
}

func TestListenerTimeoutsRejectUnreapableIdleConns(t *testing.T) {
	c := Default()
	c.Security.IdleTimeout = "0"
	c.Security.ReadTimeout = "0"
	// net/http derives IdleTimeout from ReadTimeout, so zeroing both means
	// idle keep-alives are never reaped. That must not be a silent config.
	if _, err := c.ListenerTimeouts(); err == nil {
		t.Fatal("idle_timeout=0 with read_timeout=0 should be rejected")
	}
	if err := c.Validate(); err == nil {
		t.Fatal("Validate should surface the same rejection")
	}

	// Either one alone is fine.
	c.Security.ReadTimeout = "5m"
	if _, err := c.ListenerTimeouts(); err != nil {
		t.Fatalf("idle_timeout=0 with a read timeout should be allowed: %v", err)
	}
}

func TestListenerTimeoutsRejectGarbage(t *testing.T) {
	c := Default()
	c.Security.ReadTimeout = "5 minutes"
	if _, err := c.ListenerTimeouts(); err == nil {
		t.Fatal("unparseable duration should be rejected")
	}
	c = Default()
	c.Security.MaxConns = -1
	if _, err := c.ListenerTimeouts(); err == nil {
		t.Fatal("negative max_conns should be rejected")
	}
}

func TestDevEnvRejectedWithHTTPSBaseURL(t *testing.T) {
	// env=dev relaxes the CSRF origin check and mounts /api/debug, so it must
	// not be combinable with what is obviously a real deployment.
	c := Default()
	c.Env = "dev"
	c.BaseURL = "https://notes.example.com"
	if err := c.Validate(); err == nil {
		t.Fatal("env=dev with an https base_url should be rejected")
	}
	// The normal dev case still works.
	c.BaseURL = "http://127.0.0.1:22300"
	if err := c.Validate(); err != nil {
		t.Fatalf("env=dev on http should be allowed: %v", err)
	}
}

func TestProdRequiresNamedProxiesWithProxyCount(t *testing.T) {
	// A bare count trusts any peer's X-Forwarded-For, letting anyone who can
	// reach the app port pick their own rate-limit bucket and audit identity.
	c := Default()
	c.Security.TrustedProxyCount = 1
	if err := c.Validate(); err == nil {
		t.Fatal("trusted_proxy_count without trusted_proxies should be rejected in prod")
	}
	c.Security.TrustedProxies = []string{"172.16.0.0/12"}
	if err := c.Validate(); err != nil {
		t.Fatalf("count plus a CIDR list should be accepted: %v", err)
	}
	// Neither set is fine (direct exposure); the serve path warns instead.
	c = Default()
	if err := c.Validate(); err != nil {
		t.Fatalf("no proxy config should be allowed: %v", err)
	}
	if c.ProxyTrustConfigured() {
		t.Fatal("ProxyTrustConfigured should be false with no proxy settings")
	}
}
