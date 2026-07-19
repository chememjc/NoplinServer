// Package config loads Noplin Server configuration from a TOML file with
// NOPLIN_* environment-variable overrides.
package config

import (
	"fmt"
	"net/url"
	"os"
	"strconv"
	"time"

	"github.com/BurntSushi/toml"

	"curtisanalytical.com/noplin/internal/email"
)

type Web struct {
	Enabled       bool `toml:"enabled"`
	SecureCookies bool `toml:"secure_cookies"`
}

// TwoFA is the global 2FA policy. Enabled is an admin-level "allow 2FA" switch;
// enrollment itself is per-user. Issuer labels the account in authenticator
// apps (defaults to the BaseURL host when empty).
type TwoFA struct {
	Enabled bool   `toml:"enabled"`
	Issuer  string `toml:"issuer"`
}

type Backup struct {
	Enabled  bool   `toml:"enabled"`
	Interval string `toml:"interval"` // Go duration string, e.g. "24h"
	Dir      string `toml:"dir"`      // default <data_dir>/backups
	Retain   int    `toml:"retain"`   // snapshots to keep
	Gzip     bool   `toml:"gzip"`
}

// DBConfig selects and configures the database backend. Driver "sqlite" (the
// default) ignores DSN and MaxConns; the database file lives at
// Config.DBPath(). Drivers "postgres" and "mysql" require DSN and open a
// single pool sized to MaxConns.
type DBConfig struct {
	Driver   string `toml:"driver"`    // "sqlite" (default), "postgres" or "mysql"
	DSN      string `toml:"dsn"`       // required for postgres/mysql
	MaxConns int    `toml:"max_conns"` // pool size for postgres/mysql
}

type Config struct {
	Listen          string `toml:"listen"`
	BaseURL         string `toml:"base_url"` // public URL behind the reverse proxy
	Env             string `toml:"env"`      // "prod" or "dev" (dev enables /api/debug)
	DataDir         string `toml:"data_dir"`
	LogLevel        string `toml:"log_level"`
	MaxItemSize     int64  `toml:"max_item_size"`    // bytes, 0 = unlimited
	MaxRequestSize  int64  `toml:"max_request_size"` // bytes
	SessionTTLHours int    `toml:"session_ttl_hours"`
	LockTTLSeconds  int    `toml:"lock_ttl_seconds"`
	DeltaLimit      int    `toml:"delta_limit"`
	ChangeTTLDays   int    `toml:"change_ttl_days"`
	// SecretKey seeds the server key used to encrypt TOTP secrets at rest and
	// sign short-lived tokens. When empty, a persistent random key is created
	// under DataDir on first run.
	SecretKey string       `toml:"secret_key"`
	Web       Web          `toml:"web"`
	TwoFA     TwoFA        `toml:"twofa"`
	SMTP      email.Config `toml:"smtp"`
	Backup    Backup       `toml:"backup"`
	DB        DBConfig     `toml:"db"`
}

// Default returns the built-in defaults, suitable for development.
func Default() Config {
	return Config{
		Listen:          "127.0.0.1:22300",
		BaseURL:         "http://127.0.0.1:22300",
		Env:             "prod",
		DataDir:         "./data",
		LogLevel:        "info",
		MaxItemSize:     0,
		MaxRequestSize:  250 << 20,
		SessionTTLHours: 12,
		LockTTLSeconds:  180,
		DeltaLimit:      200,
		ChangeTTLDays:   180,
		Web:             Web{Enabled: true, SecureCookies: true},
		TwoFA:           TwoFA{Enabled: true},
		SMTP:            email.Config{Enabled: false, Port: 587, TLSMode: "starttls"},
		Backup: Backup{
			Enabled:  true,
			Interval: "24h",
			Retain:   14,
			Gzip:     true,
		},
		DB: DBConfig{
			Driver:   "sqlite",
			MaxConns: 20,
		},
	}
}

// Load reads path (optional; empty means defaults only), applies NOPLIN_*
// environment overrides, validates and returns the config.
func Load(path string) (Config, error) {
	cfg := Default()
	if path != "" {
		if _, err := toml.DecodeFile(path, &cfg); err != nil {
			return cfg, fmt.Errorf("config %s: %w", path, err)
		}
	}
	applyEnv(&cfg)
	if cfg.Backup.Dir == "" {
		cfg.Backup.Dir = cfg.DataDir + "/backups"
	}
	if err := cfg.Validate(); err != nil {
		return cfg, err
	}
	return cfg, nil
}

func (c Config) Validate() error {
	if c.Listen == "" {
		return fmt.Errorf("listen must not be empty")
	}
	if u, err := url.Parse(c.BaseURL); err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("base_url %q must be an absolute http(s) URL", c.BaseURL)
	}
	if c.Env != "prod" && c.Env != "dev" {
		return fmt.Errorf("env must be \"prod\" or \"dev\", got %q", c.Env)
	}
	switch c.LogLevel {
	case "debug", "info", "warn", "error":
	default:
		return fmt.Errorf("log_level must be debug|info|warn|error, got %q", c.LogLevel)
	}
	if c.SessionTTLHours <= 0 || c.LockTTLSeconds <= 0 || c.DeltaLimit <= 0 || c.ChangeTTLDays <= 0 {
		return fmt.Errorf("session_ttl_hours, lock_ttl_seconds, delta_limit and change_ttl_days must be positive")
	}
	if c.MaxRequestSize <= 0 {
		return fmt.Errorf("max_request_size must be positive")
	}
	if _, err := c.BackupInterval(); err != nil {
		return err
	}
	if c.Backup.Retain <= 0 {
		return fmt.Errorf("backup.retain must be positive")
	}
	switch c.DB.Driver {
	case "sqlite", "postgres", "mysql":
	default:
		return fmt.Errorf("db.driver must be sqlite|postgres|mysql, got %q", c.DB.Driver)
	}
	if c.SMTP.Enabled {
		switch c.SMTP.TLSMode {
		case "", "starttls", "tls", "none":
		default:
			return fmt.Errorf("smtp.tls_mode must be starttls|tls|none, got %q", c.SMTP.TLSMode)
		}
		if c.SMTP.Host == "" || c.SMTP.From == "" {
			return fmt.Errorf("smtp.host and smtp.from are required when smtp.enabled")
		}
		if c.SMTP.Port <= 0 {
			return fmt.Errorf("smtp.port must be positive when smtp.enabled")
		}
	}
	if c.DB.Driver != "sqlite" {
		if c.DB.DSN == "" {
			return fmt.Errorf("db.dsn is required when db.driver is %q", c.DB.Driver)
		}
		if c.DB.MaxConns <= 0 {
			return fmt.Errorf("db.max_conns must be positive")
		}
	}
	return nil
}

// BackupInterval parses the backup interval duration.
func (c Config) BackupInterval() (time.Duration, error) {
	d, err := time.ParseDuration(c.Backup.Interval)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("backup.interval %q must be a positive duration (e.g. \"6h\")", c.Backup.Interval)
	}
	return d, nil
}

func (c Config) SessionTTL() time.Duration { return time.Duration(c.SessionTTLHours) * time.Hour }
func (c Config) LockTTL() time.Duration    { return time.Duration(c.LockTTLSeconds) * time.Second }
func (c Config) ChangeTTL() time.Duration  { return time.Duration(c.ChangeTTLDays) * 24 * time.Hour }

// DBPath is the SQLite database file location.
func (c Config) DBPath() string { return c.DataDir + "/noplin.sqlite" }

// applyEnv overrides config fields from NOPLIN_* environment variables.
// Nested sections use NOPLIN_<SECTION>_<KEY>, e.g. NOPLIN_BACKUP_DIR.
func applyEnv(c *Config) {
	str := func(key string, dst *string) {
		if v, ok := os.LookupEnv(key); ok {
			*dst = v
		}
	}
	i64 := func(key string, dst *int64) {
		if v, ok := os.LookupEnv(key); ok {
			if n, err := strconv.ParseInt(v, 10, 64); err == nil {
				*dst = n
			}
		}
	}
	num := func(key string, dst *int) {
		if v, ok := os.LookupEnv(key); ok {
			if n, err := strconv.Atoi(v); err == nil {
				*dst = n
			}
		}
	}
	boolean := func(key string, dst *bool) {
		if v, ok := os.LookupEnv(key); ok {
			if b, err := strconv.ParseBool(v); err == nil {
				*dst = b
			}
		}
	}
	str("NOPLIN_LISTEN", &c.Listen)
	str("NOPLIN_BASE_URL", &c.BaseURL)
	str("NOPLIN_ENV", &c.Env)
	str("NOPLIN_DATA_DIR", &c.DataDir)
	str("NOPLIN_LOG_LEVEL", &c.LogLevel)
	i64("NOPLIN_MAX_ITEM_SIZE", &c.MaxItemSize)
	i64("NOPLIN_MAX_REQUEST_SIZE", &c.MaxRequestSize)
	num("NOPLIN_SESSION_TTL_HOURS", &c.SessionTTLHours)
	num("NOPLIN_LOCK_TTL_SECONDS", &c.LockTTLSeconds)
	num("NOPLIN_DELTA_LIMIT", &c.DeltaLimit)
	num("NOPLIN_CHANGE_TTL_DAYS", &c.ChangeTTLDays)
	boolean("NOPLIN_WEB_ENABLED", &c.Web.Enabled)
	boolean("NOPLIN_WEB_SECURE_COOKIES", &c.Web.SecureCookies)
	boolean("NOPLIN_BACKUP_ENABLED", &c.Backup.Enabled)
	str("NOPLIN_BACKUP_INTERVAL", &c.Backup.Interval)
	str("NOPLIN_BACKUP_DIR", &c.Backup.Dir)
	num("NOPLIN_BACKUP_RETAIN", &c.Backup.Retain)
	boolean("NOPLIN_BACKUP_GZIP", &c.Backup.Gzip)
	str("NOPLIN_DB_DRIVER", &c.DB.Driver)
	str("NOPLIN_DB_DSN", &c.DB.DSN)
	num("NOPLIN_DB_MAX_CONNS", &c.DB.MaxConns)
	str("NOPLIN_SECRET_KEY", &c.SecretKey)
	boolean("NOPLIN_TWOFA_ENABLED", &c.TwoFA.Enabled)
	str("NOPLIN_TWOFA_ISSUER", &c.TwoFA.Issuer)
	boolean("NOPLIN_SMTP_ENABLED", &c.SMTP.Enabled)
	str("NOPLIN_SMTP_HOST", &c.SMTP.Host)
	num("NOPLIN_SMTP_PORT", &c.SMTP.Port)
	str("NOPLIN_SMTP_USERNAME", &c.SMTP.Username)
	str("NOPLIN_SMTP_PASSWORD", &c.SMTP.Password)
	str("NOPLIN_SMTP_FROM", &c.SMTP.From)
	str("NOPLIN_SMTP_TLS_MODE", &c.SMTP.TLSMode)
}
