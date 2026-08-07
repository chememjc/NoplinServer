// Package config loads Noplin Server configuration from a TOML file with
// NOPLIN_* environment-variable overrides.
package config

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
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

	// Password / PasswordFile supply the postgres/mysql password separately
	// from the DSN, overriding any password embedded there. PasswordFile
	// (a path, e.g. a docker/k8s secret at /run/secrets/db_password) is the
	// recommended form for containers: the DSN can then stay password-free in
	// env vars or compose files. Mutually exclusive; rejected for sqlite.
	Password     string `toml:"password"`
	PasswordFile string `toml:"password_file"`
}

// Features holds the config defaults for the toggleable feature flags Phase 11
// exposes through DB-backed settings. A stored settings override wins at
// runtime; these are the fallback defaults.
type Features struct {
	Publishing    bool `toml:"publishing"`
	FolderSharing bool `toml:"folder_sharing"`
	WebJEXImport  bool `toml:"web_jex_import"`
	WebJEXExport  bool `toml:"web_jex_export"`
	// DeltaWithItems inlines each changed item's parsed content (jopItem) into
	// delta responses so clients skip per-item fetches. Config default for the
	// feature.delta_with_items setting (the runtime kill switch).
	DeltaWithItems bool `toml:"delta_with_items"`
}

// Metrics configures the Prometheus endpoint, served on its own listener so it
// is never exposed on the public app port. Enabled is the config default for
// the feature.metrics setting; Token, when set, guards /metrics with a bearer.
type Metrics struct {
	Enabled bool   `toml:"enabled"`
	Listen  string `toml:"listen"`
	Token   string `toml:"token"`
}

// Quota holds the global default per-user storage quota (owner-charged bytes,
// 0 = unlimited). It is the config default for the quota.default_max_total_size
// setting.
type Quota struct {
	DefaultMaxTotalSize int64 `toml:"default_max_total_size"`
}

// Setup controls the first-run wizard. RequireWizard forces setup mode even
// when a usable DB is configured.
type Setup struct {
	RequireWizard bool `toml:"require_wizard"`
}

// Security holds trusted-proxy and rate-limit hardening knobs. TrustedProxies
// lists CIDRs whose X-Real-IP/X-Forwarded-For headers are honored; when empty
// (and TrustedProxyCount is 0) proxy headers are ignored and RemoteAddr is used.
type Security struct {
	TrustedProxies    []string `toml:"trusted_proxies"`
	TrustedProxyCount int      `toml:"trusted_proxy_count"`
	LoginMaxAttempts  int      `toml:"login_max_attempts"`
	LoginWindow       string   `toml:"login_window"`
	MaxWebRequestSize int64    `toml:"max_web_request_size"`

	// PublicShareRateMultiplier scales login_max_attempts for unauthenticated
	// public-share GET throttling (default 5 → 100 if login max is 20).
	// PublicShareMaxAttempts, when >0, overrides the derived value.
	PublicShareRateMultiplier int `toml:"public_share_rate_multiplier"`
	PublicShareMaxAttempts    int `toml:"public_share_max_attempts"`
	// LoginBcryptConcurrency caps simultaneous bcrypt operations process-wide.
	LoginBcryptConcurrency int `toml:"login_bcrypt_concurrency"`

	// Listener timeouts. ReadHeaderTimeout alone leaves a slow-body and an
	// idle-keep-alive hole: Go derives IdleTimeout from ReadTimeout, so with
	// both unset a connection that completes its headers is never reaped.
	// Durations are Go duration strings; "0" disables an individual timeout.
	ReadHeaderTimeout string `toml:"read_header_timeout"`
	ReadTimeout       string `toml:"read_timeout"`
	WriteTimeout      string `toml:"write_timeout"`
	IdleTimeout       string `toml:"idle_timeout"`
	MaxHeaderBytes    int    `toml:"max_header_bytes"`
	// MaxConns caps simultaneously accepted connections per listener
	// (0 = unlimited). It bounds fd/goroutine exhaustion when the app port is
	// reachable without the reverse proxy in front of it.
	MaxConns int `toml:"max_conns"`
}

// JEX configures the web JEX import path.
type JEX struct {
	MaxImportBytes int64 `toml:"max_import_bytes"`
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
	// DeltaMaxResponseBytes caps the serialized jopItem payload per delta page
	// when delta-with-items is on; a page is truncated (with has_more) once the
	// budget is hit. A single oversized item may still exceed it.
	DeltaMaxResponseBytes int64 `toml:"delta_max_response_bytes"`
	ChangeTTLDays         int   `toml:"change_ttl_days"`
	// SecretKey seeds the server key used to encrypt TOTP secrets at rest and
	// sign short-lived tokens. When empty, a persistent random key is created
	// under DataDir on first run.
	SecretKey string       `toml:"secret_key"`
	Web       Web          `toml:"web"`
	TwoFA     TwoFA        `toml:"twofa"`
	SMTP      email.Config `toml:"smtp"`
	Backup    Backup       `toml:"backup"`
	DB        DBConfig     `toml:"db"`
	Features  Features     `toml:"features"`
	Metrics   Metrics      `toml:"metrics"`
	Quota     Quota        `toml:"quota"`
	Setup     Setup        `toml:"setup"`
	Security  Security     `toml:"security"`
	JEX       JEX          `toml:"jex"`
}

// Default returns the built-in defaults, suitable for development.
func Default() Config {
	return Config{
		Listen:   "127.0.0.1:22300",
		BaseURL:  "http://127.0.0.1:22300",
		Env:      "prod",
		DataDir:  "./data",
		LogLevel: "info",
		// Non-zero by default: with both this and the storage quota unlimited,
		// any single account could exhaust the host's memory (the upload is
		// buffered) or its disk. 100 MiB comfortably covers video and PDF
		// attachments; raise it per-user via `noplin user` if needed.
		MaxItemSize: 100 << 20,
		// Item size plus room for headers and the batch envelope.
		MaxRequestSize:        110 << 20,
		SessionTTLHours:       12,
		LockTTLSeconds:        180,
		DeltaLimit:            200,
		DeltaMaxResponseBytes: 4 << 20,
		ChangeTTLDays:         180,
		Web:                   Web{Enabled: true, SecureCookies: true},
		TwoFA:                 TwoFA{Enabled: true},
		SMTP:                  email.Config{Enabled: false, Port: 587, TLSMode: "starttls"},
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
		Features: Features{Publishing: true, FolderSharing: true, WebJEXImport: true, WebJEXExport: true, DeltaWithItems: true},
		Metrics:  Metrics{Enabled: false, Listen: "127.0.0.1:9101"},
		// 5 GiB per account by default. 0 means unlimited, which is a poor
		// default on a public deployment: one account can then fill the
		// volume and take the server down for everyone.
		Quota: Quota{DefaultMaxTotalSize: 5 << 30},
		Setup: Setup{RequireWizard: false},
		Security: Security{
			LoginMaxAttempts:          20,
			LoginWindow:               "15m",
			PublicShareRateMultiplier: 5,
			PublicShareMaxAttempts:    0, // 0 = login_max * multiplier
			LoginBcryptConcurrency:    4,
			MaxWebRequestSize:         4 << 20,
			ReadHeaderTimeout:         "15s",
			// Generous enough for a large item upload, short enough to bound
			// a slow-body attacker. Behind the documented nginx these apply
			// to the buffered proxy hop, not the client's link speed.
			ReadTimeout: "5m",
			// Long streaming responses (JEX export) push their own write
			// deadline forward as they go; see web.Handler export routes.
			WriteTimeout:   "5m",
			IdleTimeout:    "90s",
			MaxHeaderBytes: 64 << 10,
			MaxConns:       512,
		},
		JEX: JEX{MaxImportBytes: 100 << 20},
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
	if c.DeltaMaxResponseBytes <= 0 {
		return fmt.Errorf("delta_max_response_bytes must be positive")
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
	if c.DB.Password != "" && c.DB.PasswordFile != "" {
		return fmt.Errorf("db.password and db.password_file are mutually exclusive")
	}
	if c.DB.Driver == "sqlite" && (c.DB.Password != "" || c.DB.PasswordFile != "") {
		return fmt.Errorf("db.password/db.password_file require db.driver postgres or mysql (sqlite has no password)")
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
		// An empty external DSN is intentionally NOT an error: the serve boot
		// flow enters the first-run setup wizard, which collects and persists
		// the connection string (see cmd/noplin/serve.go). A non-empty DSN
		// still requires a positive pool size.
		if c.DB.DSN != "" && c.DB.MaxConns <= 0 {
			return fmt.Errorf("db.max_conns must be positive")
		}
	}
	// L-series: never run with insecure cookies in production.
	if c.Env == "prod" && c.Web.Enabled && !c.Web.SecureCookies {
		return fmt.Errorf("web.secure_cookies must be true when env is \"prod\"")
	}
	// env="dev" downgrades real controls: the CSRF origin check falls open for
	// requests carrying neither Origin nor Referer, and POST /api/debug is
	// mounted. An https base URL means this is a real deployment, so treat the
	// combination as a misconfiguration rather than letting a stray NOPLIN_ENV
	// quietly weaken a public server.
	if c.Env == "dev" && strings.HasPrefix(strings.ToLower(c.BaseURL), "https://") {
		return fmt.Errorf("env must not be \"dev\" when base_url is https (dev relaxes the CSRF origin check and mounts /api/debug)")
	}
	if c.Security.LoginMaxAttempts <= 0 {
		return fmt.Errorf("security.login_max_attempts must be positive")
	}
	if c.Security.PublicShareRateMultiplier < 0 {
		return fmt.Errorf("security.public_share_rate_multiplier must not be negative")
	}
	if c.Security.PublicShareMaxAttempts < 0 {
		return fmt.Errorf("security.public_share_max_attempts must not be negative")
	}
	if c.Security.LoginBcryptConcurrency < 0 {
		return fmt.Errorf("security.login_bcrypt_concurrency must not be negative")
	}
	if _, err := c.LoginWindow(); err != nil {
		return err
	}
	if c.Security.MaxWebRequestSize <= 0 {
		return fmt.Errorf("security.max_web_request_size must be positive")
	}
	if c.JEX.MaxImportBytes <= 0 {
		return fmt.Errorf("jex.max_import_bytes must be positive")
	}
	if _, err := c.ListenerTimeouts(); err != nil {
		return err
	}
	for _, cidr := range c.Security.TrustedProxies {
		if _, _, err := net.ParseCIDR(cidr); err != nil {
			return fmt.Errorf("security.trusted_proxies: %q is not a valid CIDR", cidr)
		}
	}
	// A bare proxy count trusts the X-Forwarded-For of whatever peer connects,
	// so anyone who can reach the app port directly picks their own
	// rate-limit bucket and their own audit-log identity. That is only
	// defensible if the listener is genuinely unreachable except through the
	// proxy, which is not something the process can verify — so require the
	// operator to name the proxies in production.
	if c.Env == "prod" && c.Security.TrustedProxyCount > 0 && len(c.Security.TrustedProxies) == 0 {
		return fmt.Errorf("security.trusted_proxy_count requires security.trusted_proxies (the proxy CIDRs) when env is \"prod\"")
	}
	return nil
}

// ProxyTrustConfigured reports whether any trusted-proxy policy is set. When
// false and the server sits behind a reverse proxy, every request resolves to
// the proxy's own address: rate limiting degrades to one shared bucket and the
// audit log records the proxy instead of the client. The serve path warns
// about this at startup rather than failing, since a directly-exposed
// deployment legitimately has no proxy.
func (c Config) ProxyTrustConfigured() bool {
	return len(c.Security.TrustedProxies) > 0 || c.Security.TrustedProxyCount > 0
}

// ListenerTimeouts is the parsed form of the security.*_timeout knobs.
type ListenerTimeouts struct {
	ReadHeader     time.Duration
	Read           time.Duration
	Write          time.Duration
	Idle           time.Duration
	MaxHeaderBytes int
	MaxConns       int
}

// optionalDuration parses a Go duration string, treating "" as zero. A
// negative value is rejected; zero means "no timeout" for the caller.
func optionalDuration(field, s string) (time.Duration, error) {
	if strings.TrimSpace(s) == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("%s %q is not a valid duration (e.g. \"30s\")", field, s)
	}
	if d < 0 {
		return 0, fmt.Errorf("%s must not be negative", field)
	}
	return d, nil
}

// ListenerTimeouts parses and returns the HTTP listener hardening settings.
func (c Config) ListenerTimeouts() (ListenerTimeouts, error) {
	var t ListenerTimeouts
	var err error
	if t.ReadHeader, err = optionalDuration("security.read_header_timeout", c.Security.ReadHeaderTimeout); err != nil {
		return t, err
	}
	if t.Read, err = optionalDuration("security.read_timeout", c.Security.ReadTimeout); err != nil {
		return t, err
	}
	if t.Write, err = optionalDuration("security.write_timeout", c.Security.WriteTimeout); err != nil {
		return t, err
	}
	if t.Idle, err = optionalDuration("security.idle_timeout", c.Security.IdleTimeout); err != nil {
		return t, err
	}
	if c.Security.MaxHeaderBytes < 0 {
		return t, fmt.Errorf("security.max_header_bytes must not be negative")
	}
	if c.Security.MaxConns < 0 {
		return t, fmt.Errorf("security.max_conns must not be negative")
	}
	t.MaxHeaderBytes = c.Security.MaxHeaderBytes
	t.MaxConns = c.Security.MaxConns
	// Go derives IdleTimeout from ReadTimeout when it is zero, so leaving both
	// unset would keep idle connections forever. Refuse that combination
	// rather than silently shipping the hole this setting exists to close.
	if t.Idle == 0 && t.Read == 0 {
		return t, fmt.Errorf("security.idle_timeout and security.read_timeout must not both be 0 (idle connections would never be reaped)")
	}
	return t, nil
}

// LoginWindow parses the login rate-limit window duration.
func (c Config) LoginWindow() (time.Duration, error) {
	d, err := time.ParseDuration(c.Security.LoginWindow)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("security.login_window %q must be a positive duration (e.g. \"15m\")", c.Security.LoginWindow)
	}
	return d, nil
}

// PublicShareMaxAttemptsEffective is the per-key budget for unauthenticated
// public-share GETs. Explicit public_share_max_attempts wins; otherwise
// login_max_attempts * public_share_rate_multiplier (default multiplier 5).
func (c Config) PublicShareMaxAttemptsEffective() int {
	if c.Security.PublicShareMaxAttempts > 0 {
		return c.Security.PublicShareMaxAttempts
	}
	mult := c.Security.PublicShareRateMultiplier
	if mult <= 0 {
		mult = 5
	}
	return c.Security.LoginMaxAttempts * mult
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
	// strList reads a comma-separated list. An explicitly empty value clears
	// the list, so a container can opt out of a config-file default.
	strList := func(key string, dst *[]string) {
		v, ok := os.LookupEnv(key)
		if !ok {
			return
		}
		out := []string{}
		for _, p := range strings.Split(v, ",") {
			if p = strings.TrimSpace(p); p != "" {
				out = append(out, p)
			}
		}
		*dst = out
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
	i64("NOPLIN_DELTA_MAX_RESPONSE_BYTES", &c.DeltaMaxResponseBytes)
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
	str("NOPLIN_DB_PASSWORD", &c.DB.Password)
	str("NOPLIN_DB_PASSWORD_FILE", &c.DB.PasswordFile)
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
	boolean("NOPLIN_FEATURES_PUBLISHING", &c.Features.Publishing)
	boolean("NOPLIN_FEATURES_FOLDER_SHARING", &c.Features.FolderSharing)
	boolean("NOPLIN_FEATURES_WEB_JEX_IMPORT", &c.Features.WebJEXImport)
	boolean("NOPLIN_FEATURES_WEB_JEX_EXPORT", &c.Features.WebJEXExport)
	boolean("NOPLIN_FEATURES_DELTA_WITH_ITEMS", &c.Features.DeltaWithItems)
	boolean("NOPLIN_METRICS_ENABLED", &c.Metrics.Enabled)
	str("NOPLIN_METRICS_LISTEN", &c.Metrics.Listen)
	str("NOPLIN_METRICS_TOKEN", &c.Metrics.Token)
	i64("NOPLIN_QUOTA_DEFAULT_MAX_TOTAL_SIZE", &c.Quota.DefaultMaxTotalSize)
	boolean("NOPLIN_SETUP_REQUIRE_WIZARD", &c.Setup.RequireWizard)
	// The CIDR list must be settable from the environment: without it a
	// container deployment has only TRUSTED_PROXY_COUNT to reach for, which
	// trusts the forwarding headers of whatever peer happens to connect.
	strList("NOPLIN_SECURITY_TRUSTED_PROXIES", &c.Security.TrustedProxies)
	num("NOPLIN_SECURITY_TRUSTED_PROXY_COUNT", &c.Security.TrustedProxyCount)
	num("NOPLIN_SECURITY_LOGIN_MAX_ATTEMPTS", &c.Security.LoginMaxAttempts)
	str("NOPLIN_SECURITY_LOGIN_WINDOW", &c.Security.LoginWindow)
	num("NOPLIN_SECURITY_PUBLIC_SHARE_RATE_MULTIPLIER", &c.Security.PublicShareRateMultiplier)
	num("NOPLIN_SECURITY_PUBLIC_SHARE_MAX_ATTEMPTS", &c.Security.PublicShareMaxAttempts)
	num("NOPLIN_SECURITY_LOGIN_BCRYPT_CONCURRENCY", &c.Security.LoginBcryptConcurrency)
	i64("NOPLIN_SECURITY_MAX_WEB_REQUEST_SIZE", &c.Security.MaxWebRequestSize)
	str("NOPLIN_SECURITY_READ_HEADER_TIMEOUT", &c.Security.ReadHeaderTimeout)
	str("NOPLIN_SECURITY_READ_TIMEOUT", &c.Security.ReadTimeout)
	str("NOPLIN_SECURITY_WRITE_TIMEOUT", &c.Security.WriteTimeout)
	str("NOPLIN_SECURITY_IDLE_TIMEOUT", &c.Security.IdleTimeout)
	num("NOPLIN_SECURITY_MAX_HEADER_BYTES", &c.Security.MaxHeaderBytes)
	num("NOPLIN_SECURITY_MAX_CONNS", &c.Security.MaxConns)
	i64("NOPLIN_JEX_MAX_IMPORT_BYTES", &c.JEX.MaxImportBytes)
}

// BootstrapPath is the encrypted first-run bootstrap file location, holding the
// connection string chosen through the setup wizard.
func (c Config) BootstrapPath() string { return c.DataDir + "/bootstrap.json.enc" }

// SetupTokenPath is the one-time first-run setup token file. It is written
// (0600) when the server enters setup mode and removed once the wizard
// completes; the token gates every /setup* request to a local operator.
func (c Config) SetupTokenPath() string { return c.DataDir + "/setup.token" }
