// Package settings provides DB-backed runtime configuration for Noplin Server:
// feature flags and quota defaults that an administrator can toggle live,
// without a restart.
//
// Precedence: a value stored in the settings table wins; in its absence the
// TOML/config default supplied by the caller applies. Reads are served from a
// small in-memory cache refreshed on write and on a short TTL, so gating a
// feature is cheap and a toggle takes effect within seconds across the process.
package settings

import (
	"context"
	"strconv"
	"sync"
	"time"

	"curtisanalytical.com/noplin/internal/store"
)

// Setting keys. Feature flags are booleans; quota defaults are integers.
const (
	FeatureSMTP              = "feature.smtp"
	FeatureTwoFA             = "feature.twofa"
	FeaturePublishing        = "feature.publishing"
	FeatureFolderSharing     = "feature.folder_sharing"
	FeatureWebJEXImport      = "feature.web_jex_import"
	FeatureWebJEXExport      = "feature.web_jex_export"
	FeatureDeltaWithItems    = "feature.delta_with_items"
	FeatureMetrics           = "feature.metrics"
	QuotaDefaultMaxTotalSize = "quota.default_max_total_size"

	// SMTP delivery settings. Seeded ONCE from the [smtp] config-file section
	// when none of these keys exist in the database (fresh install or first
	// boot after upgrade); from then on the database values are authoritative
	// and the config file is ignored for SMTP. SMTPPassword is stored sealed
	// with the server key (see web.Handler smtp handlers), prefixed "enc:".
	SMTPHost     = "smtp.host"
	SMTPPort     = "smtp.port"
	SMTPUsername = "smtp.username"
	SMTPPassword = "smtp.password"
	SMTPFrom     = "smtp.from"
	SMTPTLSMode  = "smtp.tls_mode"

	// BrandingAppName overrides the product name shown in the web UI.
	BrandingAppName = "branding.app_name"
	// BrandingLogoVersion and BrandingFaviconVersion are the public
	// ETag/cache-buster source, bumped on every upload, selection change, and
	// deletion of the active slot, so a page render can key an <img>/<link>
	// URL off the version string alone without querying the setting_blobs
	// table.
	BrandingLogoVersion    = "branding.logo_version"
	BrandingFaviconVersion = "branding.favicon_version"
	// BrandingLogoActive and BrandingFaviconActive select which gallery entry
	// each asset serves: "default" (also the meaning when the key is absent),
	// "alt-default" (the other asset's embedded default), or "1".."5" (upload
	// slot number).
	BrandingLogoActive    = "branding.logo.active"
	BrandingFaviconActive = "branding.favicon.active"

	// NotesMaxWidthDefault is the system-wide maximum note text width in
	// pixels (default 1200). NotesMaxWidthOverride, when true (the default),
	// lets each user override it from their /account page; when false the
	// account section is hidden and stored per-user values are ignored. This
	// is a UI-behavior setting, NOT a feature gate — featureEnabled() must
	// not be consulted for it.
	NotesMaxWidthDefault  = "notes.max_width_default"
	NotesMaxWidthOverride = "notes.max_width_allow_override"

	// Backup schedule, editable at runtime from /admin/backup. The [backup]
	// config-file section supplies the defaults when these keys are absent.
	// BackupIntervalValue and BackupIntervalUnit ("hours" or "days") together
	// express the interval; BackupAnchorTime ("HH:MM", server-local) phases
	// the run grid so snapshots land in low-use hours. The four schedule keys
	// are written ONLY by the dedicated /admin/backup/schedule handler, which
	// validates them as a unit — they must never join the generic
	// /admin/settings allowlist.
	BackupEnabled       = "backup.enabled"
	BackupIntervalValue = "backup.interval_value"
	BackupIntervalUnit  = "backup.interval_unit"
	BackupAnchorTime    = "backup.anchor_time"
	// BackupLastRunMS / BackupLastStatus are written by the backup runner
	// after every attempt (scheduled or manual) — display/diagnostics only,
	// never scheduling input, and never writable from any HTTP surface.
	BackupLastRunMS  = "backup.last_run_ms"
	BackupLastStatus = "backup.last_status"
)

// cacheTTL bounds how long a cached settings snapshot is served before a
// refresh, so an override toggled in one process (or by another) is picked up
// within a few seconds.
const cacheTTL = 5 * time.Second

// Service reads and writes runtime settings with a short-TTL cache.
type Service struct {
	st  store.Store
	ttl time.Duration
	now func() int64

	mu       sync.RWMutex
	cache    map[string]string
	loadedAt int64
	loaded   bool
}

// NewService builds a settings service over st. Callers supply the config
// default at each getter call; the store's rows override it when present.
func NewService(st store.Store) *Service {
	return &Service{st: st, ttl: cacheTTL, now: func() int64 { return time.Now().UnixMilli() }}
}

// snapshot returns the current override map, refreshing from the store when the
// cache is empty or stale. A store error preserves the last-known snapshot
// (config defaults still apply for missing keys), so a transient DB blip never
// flips a feature.
func (s *Service) snapshot() map[string]string {
	s.mu.RLock()
	if s.loaded && s.now()-s.loadedAt < s.ttl.Milliseconds() {
		c := s.cache
		s.mu.RUnlock()
		return c
	}
	s.mu.RUnlock()
	return s.reload()
}

func (s *Service) reload() map[string]string {
	m, err := s.st.Read().SettingAll(context.Background())
	if err != nil {
		s.mu.RLock()
		c := s.cache
		s.mu.RUnlock()
		if c != nil {
			return c
		}
		return map[string]string{}
	}
	s.mu.Lock()
	s.cache = m
	s.loadedAt = s.now()
	s.loaded = true
	s.mu.Unlock()
	return m
}

// Reload forces an immediate cache refresh from the store. Mainly for tests.
func (s *Service) Reload() { s.reload() }

// Lookup returns the stored override for key and whether one exists (used to
// display a setting's source: "db" vs "default").
func (s *Service) Lookup(key string) (raw string, fromDB bool) {
	v, ok := s.snapshot()[key]
	return v, ok
}

// Bool returns the boolean setting for key, or def if unset/unparsable.
func (s *Service) Bool(key string, def bool) bool {
	if v, ok := s.snapshot()[key]; ok {
		if b, err := strconv.ParseBool(v); err == nil {
			return b
		}
	}
	return def
}

// String returns the string setting for key, or def if unset.
func (s *Service) String(key, def string) string {
	if v, ok := s.snapshot()[key]; ok {
		return v
	}
	return def
}

// Int returns the integer setting for key, or def if unset/unparsable.
func (s *Service) Int(key string, def int64) int64 {
	if v, ok := s.snapshot()[key]; ok {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return n
		}
	}
	return def
}

// SetString writes an override and refreshes the cache so the change is
// effective immediately in this process.
func (s *Service) SetString(ctx context.Context, key, value string) error {
	if err := s.st.WriteTx(ctx, func(q store.Q) error {
		return q.SettingSet(ctx, key, value, s.now())
	}); err != nil {
		return err
	}
	s.reload()
	return nil
}

// SetMany writes several overrides in one transaction — all land or none do
// — then refreshes the cache. Use for values that must stay consistent as a
// tuple (e.g. the backup schedule), where independent writes could persist a
// torn combination nobody configured.
func (s *Service) SetMany(ctx context.Context, kv map[string]string) error {
	if err := s.st.WriteTx(ctx, func(q store.Q) error {
		for k, v := range kv {
			if err := q.SettingSet(ctx, k, v, s.now()); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	s.reload()
	return nil
}

// SetBool writes a boolean override.
func (s *Service) SetBool(ctx context.Context, key string, v bool) error {
	return s.SetString(ctx, key, strconv.FormatBool(v))
}

// SetInt writes an integer override.
func (s *Service) SetInt(ctx context.Context, key string, v int64) error {
	return s.SetString(ctx, key, strconv.FormatInt(v, 10))
}

// Delete removes an override, reverting key to its config default.
func (s *Service) Delete(ctx context.Context, key string) error {
	if err := s.st.WriteTx(ctx, func(q store.Q) error {
		return q.SettingDelete(ctx, key)
	}); err != nil {
		return err
	}
	s.reload()
	return nil
}
