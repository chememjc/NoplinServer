-- setting_blobs holds admin-uploaded branding assets (logo/favicon), keyed
-- like "branding.logo" / "branding.favicon" (PostgreSQL). See
-- sqlite/0007_branding.sql for why this is a separate table from settings
-- rather than another svalue.
CREATE TABLE setting_blobs (
    skey         TEXT PRIMARY KEY,
    mime         TEXT NOT NULL,
    content      BYTEA NOT NULL,
    updated_time BIGINT NOT NULL
);
