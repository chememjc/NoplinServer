package jex

import (
	"archive/tar"
	"context"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"

	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/serial"
	"curtisanalytical.com/noplin/internal/service"
	"curtisanalytical.com/noplin/internal/store"
)

var (
	hexIDRe   = regexp.MustCompile(`^[0-9a-fA-F]{32}$`)
	mdNameRe  = regexp.MustCompile(`^[0-9a-fA-F]{32}\.md$`)
	resNameRe = regexp.MustCompile(`^resources/([0-9a-fA-F]{32})(?:\.[^/]+)?$`)
	bodyRefRe = regexp.MustCompile(`:/([0-9a-fA-F]{32})`)
)

// Per-archive limits. The uploaded archive is already size-capped by the
// caller (jex.max_import_bytes), but that bounds bytes on the wire, not
// resident memory: .md entries are parsed and every *serial.Doc is retained
// until pass 2, so an archive made entirely of item files turns its whole size
// into live heap. These caps bound that independently.
const (
	// maxMDEntryBytes bounds a single item file. Typical notes are a few KB,
	// but notes with pasted tables, long logs or inline base64 data URIs
	// legitimately run to several MB — and silently skipping one is data loss
	// on a restore. 16 MiB is comfortably above real content while still
	// bounding heap (maxEntries is the other half of that bound).
	maxMDEntryBytes = 16 << 20
	// maxEntries bounds how many item files one archive may contain.
	maxEntries = 200_000
)

// Stats summarizes one Import run.
type Stats struct {
	Notes     int
	Folders   int
	Resources int
	Tags      int
	NoteTags  int
	Blobs     int
	// Skipped lists archive entries or items that were dropped rather than
	// imported (dangling note_tags, unparsable/unrecognized entries), one
	// human-readable reason per line.
	Skipped []string
}

// mdEntry is one parsed "<id>.md" archive entry, keyed by its original
// (pre-remap) id.
type mdEntry struct {
	id  string
	typ int
	doc *serial.Doc
}

// Import reads a JEX tar archive from r and saves its items under user via
// items. Every item id in the archive is remapped to a freshly generated
// id (collision-safe re-import: importing the same archive twice, or into
// a store that already has items with the same ids, always produces new,
// distinct items). parent_id/note_id/tag_id references are rewritten to
// the new ids; references that don't resolve within the archive are
// dropped to root (parent_id) or cause the item to be skipped (note_tag).
// share_id/is_shared are cleared, since a sharing relationship can't
// survive a move to a new set of ids. E2EE-flagged items are imported
// verbatim (still encrypted, since Import has no key material) — the
// server neither decrypts nor re-encrypts on import.
//
// st is accepted for parity with the store-backed write path and room for
// a future single-transaction import; the current implementation writes
// each item through items.Save, which is itself atomic per item.
func Import(ctx context.Context, items *service.Items, st store.Store, user *model.User, r io.Reader) (*Stats, error) {
	tmpDir, err := os.MkdirTemp("", "noplin-jex-import-*")
	if err != nil {
		return nil, fmt.Errorf("jex: create temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	stats := &Stats{}
	var entries []mdEntry
	blobPaths := map[string]string{} // original id -> spooled blob file path

	// Pass 1: stream the tar once. .md entries are small and buffered in
	// memory; resource blobs are spooled to disk so a large archive never
	// needs to be held in memory all at once.
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("jex: read archive: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue // directories, etc.
		}
		name := strings.TrimPrefix(strings.TrimPrefix(hdr.Name, "./"), "/")

		switch {
		case mdNameRe.MatchString(name):
			if len(entries) >= maxEntries {
				return nil, fmt.Errorf("jex: archive contains more than %d item files", maxEntries)
			}
			// LimitReader with one spare byte so an oversized entry is
			// detected rather than silently truncated into a parse error.
			content, err := io.ReadAll(io.LimitReader(tr, maxMDEntryBytes+1))
			if err != nil {
				return nil, fmt.Errorf("jex: read %s: %w", name, err)
			}
			if len(content) > maxMDEntryBytes {
				stats.Skipped = append(stats.Skipped, fmt.Sprintf("%s: item file exceeds %d bytes", name, maxMDEntryBytes))
				continue
			}
			doc, err := serial.ParseDoc(content)
			if err != nil {
				stats.Skipped = append(stats.Skipped, fmt.Sprintf("%s: %v", name, err))
				continue
			}
			id, ok := doc.GetProp("id")
			if !ok || !hexIDRe.MatchString(id) {
				stats.Skipped = append(stats.Skipped, fmt.Sprintf("%s: missing or invalid id", name))
				continue
			}
			typeStr, ok := doc.Props.Get("type_")
			typ, atoiErr := strconv.Atoi(strings.TrimSpace(typeStr))
			if !ok || atoiErr != nil {
				stats.Skipped = append(stats.Skipped, fmt.Sprintf("%s: missing or invalid type_", name))
				continue
			}
			entries = append(entries, mdEntry{id: strings.ToLower(id), typ: typ, doc: doc})

		case resNameRe.MatchString(name):
			id := strings.ToLower(resNameRe.FindStringSubmatch(name)[1])
			f, err := os.CreateTemp(tmpDir, "blob-*")
			if err != nil {
				return nil, fmt.Errorf("jex: spool %s: %w", name, err)
			}
			_, copyErr := io.Copy(f, tr)
			closeErr := f.Close()
			if copyErr != nil {
				return nil, fmt.Errorf("jex: spool %s: %w", name, copyErr)
			}
			if closeErr != nil {
				return nil, fmt.Errorf("jex: spool %s: %w", name, closeErr)
			}
			blobPaths[id] = f.Name()

		default:
			// Directory placeholders, macOS resource forks, README files,
			// etc: not part of the format, silently ignored.
		}
	}

	// Every id seen in the archive always gets a fresh id, whether or not
	// it collides with anything already in the store.
	remap := make(map[string]string, len(entries))
	for _, e := range entries {
		if _, ok := remap[e.id]; !ok {
			remap[e.id] = model.NewID()
		}
	}

	byType := map[int][]mdEntry{}
	for _, e := range entries {
		byType[e.typ] = append(byType[e.typ], e)
	}

	save := func(e mdEntry) error {
		_, err := items.Save(ctx, user, remap[e.id]+".md", e.doc.Bytes(), "")
		return err
	}

	// Folders first, then resources (with their blobs), then notes, tags,
	// and note_tags. The server doesn't require parents before children,
	// but this order is tidy and matches how a human would read the
	// archive back.
	for _, e := range byType[model.JopFolder] {
		remapCommon(e.doc, remap)
		if err := save(e); err != nil {
			return stats, err
		}
		stats.Folders++
	}

	for _, e := range byType[model.JopResource] {
		remapCommon(e.doc, remap)
		if err := save(e); err != nil {
			return stats, err
		}
		stats.Resources++
		if path, ok := blobPaths[e.id]; ok {
			blob, err := os.ReadFile(path)
			if err != nil {
				return stats, fmt.Errorf("jex: read spooled blob for %s: %w", e.id, err)
			}
			if _, err := items.Save(ctx, user, ".resource/"+remap[e.id], blob, ""); err != nil {
				return stats, err
			}
			stats.Blobs++
		}
	}

	for _, e := range byType[model.JopNote] {
		remapCommon(e.doc, remap)
		if e.doc.Body != "" {
			e.doc.Body = bodyRefRe.ReplaceAllStringFunc(e.doc.Body, func(m string) string {
				if nv, ok := remap[strings.ToLower(m[2:])]; ok {
					return ":/" + nv
				}
				return m
			})
		}
		if v, ok := e.doc.GetProp("conflict_original_id"); ok && v != "" {
			if nv, ok := remap[strings.ToLower(v)]; ok {
				e.doc.SetProp("conflict_original_id", nv)
			}
		}
		if err := save(e); err != nil {
			return stats, err
		}
		stats.Notes++
	}

	for _, e := range byType[model.JopTag] {
		remapCommon(e.doc, remap)
		if err := save(e); err != nil {
			return stats, err
		}
		stats.Tags++
	}

	for _, e := range byType[model.JopNoteTag] {
		noteID, _ := e.doc.GetProp("note_id")
		tagID, _ := e.doc.GetProp("tag_id")
		newNoteID, okNote := remap[strings.ToLower(noteID)]
		newTagID, okTag := remap[strings.ToLower(tagID)]
		if !okNote || !okTag {
			stats.Skipped = append(stats.Skipped, fmt.Sprintf(
				"note_tag %s: dangling reference (note_id=%q tag_id=%q)", e.id, noteID, tagID))
			continue
		}
		e.doc.SetProp("id", remap[e.id])
		e.doc.SetProp("note_id", newNoteID)
		e.doc.SetProp("tag_id", newTagID)
		clearShare(e.doc)
		if err := save(e); err != nil {
			return stats, err
		}
		stats.NoteTags++
	}

	// Anything else in the archive (settings, master keys, revisions, ...)
	// isn't part of the JEX-covered type set; note it and move on.
	for typ, es := range byType {
		switch typ {
		case model.JopFolder, model.JopResource, model.JopNote, model.JopTag, model.JopNoteTag:
			continue
		}
		for _, e := range es {
			stats.Skipped = append(stats.Skipped, fmt.Sprintf("%s.md: unsupported type_ %d", e.id, typ))
		}
	}

	return stats, nil
}

// remapCommon rewrites the fields shared by folder/resource/note/tag
// items: id, parent_id, share_id, is_shared.
func remapCommon(doc *serial.Doc, remap map[string]string) {
	if id, ok := doc.GetProp("id"); ok {
		if nv, ok := remap[strings.ToLower(id)]; ok {
			doc.SetProp("id", nv)
		}
	}
	if v, ok := doc.GetProp("parent_id"); ok && v != "" {
		if nv, ok := remap[strings.ToLower(v)]; ok {
			doc.SetProp("parent_id", nv)
		} else {
			doc.SetProp("parent_id", "") // unresolved parent: reparent to root
		}
	}
	clearShare(doc)
}

// clearShare blanks share_id/is_shared when present: a sharing
// relationship can't survive a move to a new set of item ids.
func clearShare(doc *serial.Doc) {
	if _, ok := doc.GetProp("share_id"); ok {
		doc.SetProp("share_id", "")
	}
	if _, ok := doc.GetProp("is_shared"); ok {
		doc.SetProp("is_shared", "0")
	}
}
