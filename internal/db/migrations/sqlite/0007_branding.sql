-- setting_blobs holds admin-uploaded branding assets (logo/favicon) keyed like
-- "branding.logo" / "branding.favicon", plus their content type (SQLite).
--
-- These do not belong in the settings table: settings.svalue is TEXT, which
-- SQLite treats as UTF-8/UTF-16 text — an arbitrary binary blob (a PNG,
-- typically) either fails to round-trip through the text storage class or
-- gets corrupted on re-encoding, and browsers cap comfortable TEXT-column
-- payloads well below what a reasonable logo upload needs. A dedicated BLOB
-- column sidesteps both problems and keeps the small, frequently-read
-- settings table free of large rows.
--
-- mime is the asset's Content-Type, stored alongside the bytes so a GET
-- handler can serve it without re-sniffing or hardcoding a type per key.
CREATE TABLE setting_blobs (
    skey         TEXT PRIMARY KEY,
    mime         TEXT NOT NULL,
    content      BLOB NOT NULL,
    updated_time INTEGER NOT NULL
);
