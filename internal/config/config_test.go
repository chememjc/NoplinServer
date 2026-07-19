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
