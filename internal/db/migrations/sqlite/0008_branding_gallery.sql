-- Branding assets move from single-slot blobs to a gallery (SQLite). Upload
-- slots are stored as "branding.<asset>.<n>" (n = 1..5) in setting_blobs, and
-- the active selection as "branding.<asset>.active" in settings; the old
-- single-slot keys ("branding.logo" / "branding.favicon") and their version
-- counters are no longer read.
--
-- Pre-gallery uploads are intentionally discarded rather than migrated into a
-- slot (product decision: start fresh), which reverts any server with a
-- custom logo/favicon to the embedded defaults.
--
-- Both DELETEs are idempotent — they match specific keys and deleting an
-- absent row is a no-op — which matters because the migration runner re-runs
-- the last migration in tests.
DELETE FROM setting_blobs WHERE skey IN ('branding.logo', 'branding.favicon');
DELETE FROM settings WHERE skey IN ('branding.logo_version', 'branding.favicon_version');
