-- setting_blobs holds admin-uploaded branding assets (logo/favicon), keyed
-- like "branding.logo" / "branding.favicon" (MySQL/MariaDB). See
-- sqlite/0007_branding.sql for why this is a separate table from settings
-- rather than another svalue. skey uses VARCHAR(191) so it fits a utf8mb4
-- primary key under the InnoDB index-length limit; content is MEDIUMBLOB
-- (16MB) rather than BLOB (64KB), which a logo image can exceed, and BLOB is
-- binary storage so it is immune to the charset corruption a TEXT column
-- would risk for arbitrary bytes.
CREATE TABLE setting_blobs (
    skey         VARCHAR(191) PRIMARY KEY,
    mime         VARCHAR(127) NOT NULL,
    content      MEDIUMBLOB NOT NULL,
    updated_time BIGINT NOT NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
