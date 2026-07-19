// Package jex implements the JEX (Joplin Export) archive format: a plain,
// uncompressed tar file containing serialized items and resource blobs, used
// to move a user's data in or out of Noplin Server independently of sync.
//
// Layout, flat at the archive root:
//   - "<32hex>.md" — one entry per Joplin item (notes, folders, resources,
//     tags, note_tags), the exact bytes stored on the sync server.
//   - "resources/<32hex>.<ext>" — the binary blob for a resource item,
//     where <ext> is the resource's file_extension prop (omitted from the
//     name when that prop is empty).
package jex

import (
	"archive/tar"
	"context"
	"fmt"
	"io"
	"regexp"
	"time"

	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/serial"
	"curtisanalytical.com/noplin/internal/store"
)

// extRe matches a safe resource file_extension: letters/digits only, no
// path separators (defense in depth beyond what serial already trusts).
var extRe = regexp.MustCompile(`^[0-9a-zA-Z]+$`)

// ExportStats summarizes an ExportItems run. Warnings collects non-fatal
// omissions (a missing/unparsable resource blob); EncryptedSkipped counts items
// left out because skipEncrypted was set and they carried encrypted content.
type ExportStats struct {
	Warnings         []string
	EncryptedSkipped int
}

// Export streams every Joplin item belonging to userID as a JEX tar archive
// to w. Items are written verbatim as "<jop_id>.md" with their stored
// content; resource items additionally get their blob written as
// "resources/<jop_id>[.<file_extension>]" when the blob exists.
//
// A resource whose blob is missing, or whose content fails to parse, is
// still exported as a .md entry; the omission is recorded in the returned
// warnings rather than aborting the export.
//
// This is a thin wrapper over ExportItems on the account's full item set with
// encrypted items exported verbatim (skipEncrypted=false), preserving the CLI
// export behavior byte-for-byte.
func Export(ctx context.Context, q store.Q, userID string, w io.Writer) ([]string, error) {
	metas, err := q.ListItemMetas(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("jex: list items: %w", err)
	}
	stats, err := ExportItems(ctx, q, userID, metas, w, false)
	if stats == nil {
		return nil, err
	}
	return stats.Warnings, err
}

// ExportItems streams the given item metas as a JEX tar archive to w. metas
// must have been obtained through an access-scoped query for userID (each
// per-item read is itself scoped via ItemByName). When skipEncrypted is set,
// an item whose stored content is E2EE-encrypted is left out entirely (no .md
// entry) and counted in ExportStats.EncryptedSkipped.
func ExportItems(ctx context.Context, q store.Q, userID string, metas []model.Item, w io.Writer, skipEncrypted bool) (*ExportStats, error) {
	stats := &ExportStats{}
	tw := tar.NewWriter(w)

	for _, meta := range metas {
		if meta.JopType <= 0 {
			continue // not a serialized Joplin item (e.g. a raw resource blob)
		}
		if skipEncrypted && meta.JopEncryptionApplied {
			stats.EncryptedSkipped++
			continue
		}
		full, err := q.ItemByName(ctx, userID, meta.Name)
		if err != nil {
			return stats, fmt.Errorf("jex: read %s: %w", meta.Name, err)
		}
		if full == nil {
			continue // deleted between listing and read
		}
		if err := writeEntry(tw, full.JopID+".md", full.Content, full.UpdatedTime); err != nil {
			return stats, err
		}

		if full.JopType != model.JopResource {
			continue
		}
		doc, err := serial.ParseDoc(full.Content)
		if err != nil {
			stats.Warnings = append(stats.Warnings, fmt.Sprintf("resource %s: parse content: %v", full.JopID, err))
			continue
		}
		blobName := ".resource/" + full.JopID
		blob, err := q.ItemByName(ctx, userID, blobName)
		if err != nil {
			return stats, fmt.Errorf("jex: read %s: %w", blobName, err)
		}
		if blob == nil {
			stats.Warnings = append(stats.Warnings, fmt.Sprintf("resource %s: missing blob %s", full.JopID, blobName))
			continue
		}
		name := "resources/" + full.JopID
		if ext, _ := doc.GetProp("file_extension"); ext != "" && extRe.MatchString(ext) {
			name += "." + ext
		}
		if err := writeEntry(tw, name, blob.Content, blob.UpdatedTime); err != nil {
			return stats, err
		}
	}

	if err := tw.Close(); err != nil {
		return stats, fmt.Errorf("jex: close archive: %w", err)
	}
	return stats, nil
}

// writeEntry writes one regular-file tar entry. Header.Format is left
// unset so archive/tar picks the narrowest USTAR-compatible encoding
// (falling back to PAX/GNU extensions only if a field requires it).
func writeEntry(tw *tar.Writer, name string, content []byte, updatedMS int64) error {
	hdr := &tar.Header{
		Name:    name,
		Mode:    0644,
		Size:    int64(len(content)),
		ModTime: time.UnixMilli(updatedMS),
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return fmt.Errorf("jex: write header for %s: %w", name, err)
	}
	if _, err := tw.Write(content); err != nil {
		return fmt.Errorf("jex: write content for %s: %w", name, err)
	}
	return nil
}
