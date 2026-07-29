-- Branding assets move from single-slot blobs to a gallery (MySQL/MariaDB).
-- Upload slots are stored as "branding.<asset>.<n>" (n = 1..5) in
-- setting_blobs, the active selection as "branding.<asset>.active" in
-- settings. Pre-gallery uploads are intentionally discarded (product
-- decision: start fresh), reverting servers to the embedded defaults. Both
-- DELETEs are idempotent, which matters because the migration runner re-runs
-- the last migration in tests. See sqlite/0008_branding_gallery.sql for the
-- full rationale.
DELETE FROM setting_blobs WHERE skey IN ('branding.logo', 'branding.favicon');
DELETE FROM settings WHERE skey IN ('branding.logo_version', 'branding.favicon_version');
