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
