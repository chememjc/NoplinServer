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

// Mode selects how Import reconciles archive items with existing owned items.
//
//   - ModeAdditive (default): remap every archive id to a fresh id (always
//     insert; safe to repeat).
//   - ModeOverwrite: preserve archive ids and always write archive content.
//     Callers that want a true restore should WipeOwnedData first.
//   - ModeMergeNewest: on owned id collision keep the side with the larger
//     Joplin updated_time prop; ties prefer the archive (backup).
//   - ModeBackupWins: on owned id collision always take the archive.
//   - ModeLocalWins: on owned id collision keep local and skip the archive item.
type Mode string

const (
	ModeAdditive     Mode = "additive"
	ModeOverwrite    Mode = "overwrite"
	ModeMergeNewest  Mode = "merge-newest"
	ModeBackupWins   Mode = "backup-wins"
	ModeLocalWins    Mode = "local-wins"
)

// ParseMode maps a user/CLI string to a Mode. Empty defaults to additive.
func ParseMode(s string) (Mode, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return ModeAdditive, nil
	}
	switch Mode(s) {
	case ModeAdditive, ModeOverwrite, ModeMergeNewest, ModeBackupWins, ModeLocalWins:
		return Mode(s), nil
	default:
		return "", fmt.Errorf("unknown import mode %q (want additive, overwrite, merge-newest, backup-wins, local-wins)", s)
	}
}

// Stats summarizes one Import run.
type Stats struct {
	Notes     int
	Folders   int
	Resources int
	Tags      int
	NoteTags  int
	Blobs     int
	// Updated counts archive items that replaced an existing owned item.
	Updated int
	// KeptLocal counts archive items skipped because local won the conflict.
	KeptLocal int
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

// Import is ModeAdditive: every item id is remapped. See ImportWithMode.
func Import(ctx context.Context, items *service.Items, st store.Store, user *model.User, r io.Reader) (*Stats, error) {
	return ImportWithMode(ctx, items, st, user, r, ModeAdditive)
}

// ImportWithMode reads a JEX tar archive from r and saves its items under user.
//
// Additive mode remaps every id (collision-safe re-import). All other modes
// preserve archive ids so restores and merges can match existing notes.
// parent_id/note_id/tag_id references are rewritten according to the remap
// map; share_id/is_shared are always cleared. E2EE items are imported
// verbatim (still encrypted). Items the user does not own that happen to
// share a jop id are never overwritten — they are skipped.
//
// st is used to read local items for conflict resolution in merge modes.
func ImportWithMode(ctx context.Context, items *service.Items, st store.Store, user *model.User, r io.Reader, mode Mode) (*Stats, error) {
	if mode == "" {
		mode = ModeAdditive
	}
	if _, err := ParseMode(string(mode)); err != nil {
		return nil, err
	}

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

	// Build remap + decide which archive entries to apply.
	// decision: id -> apply (true) or skip as local-wins (false, already counted).
	remap := make(map[string]string, len(entries))
	apply := make(map[string]bool, len(entries))
	preserveIDs := mode != ModeAdditive

	for _, e := range entries {
		if _, ok := remap[e.id]; ok {
			continue
		}
		if !preserveIDs {
			remap[e.id] = model.NewID()
			apply[e.id] = true
			continue
		}

		// Preserve-id modes: identity remap when we write; may skip.
		local, err := st.Read().ItemByJopID(ctx, user.ID, e.id)
		if err != nil {
			return stats, fmt.Errorf("jex: lookup local %s: %w", e.id, err)
		}
		if local == nil {
			remap[e.id] = e.id
			apply[e.id] = true
			continue
		}
		if local.UserID != user.ID {
			// Visible via share but not owned — never overwrite another user's item.
			stats.Skipped = append(stats.Skipped, fmt.Sprintf(
				"%s.md: id exists but is not owned by this account; skipped", e.id))
			// Still map the id to itself so parent refs inside applied siblings
			// that point at this id don't reparent to root incorrectly when the
			// shared parent isn't ours to rewrite. The item itself is not written.
			remap[e.id] = e.id
			apply[e.id] = false
			continue
		}

		switch mode {
		case ModeLocalWins:
			remap[e.id] = e.id
			apply[e.id] = false
			stats.KeptLocal++
		case ModeMergeNewest:
			localMS := itemUpdatedMS(local)
			archMS := docUpdatedMS(e.doc)
			if archMS < localMS {
				remap[e.id] = e.id
				apply[e.id] = false
				stats.KeptLocal++
			} else {
				// archive newer or equal (tie -> backup wins)
				remap[e.id] = e.id
				apply[e.id] = true
			}
		case ModeBackupWins, ModeOverwrite:
			remap[e.id] = e.id
			apply[e.id] = true
		default:
			remap[e.id] = e.id
			apply[e.id] = true
		}
	}

	// Entries that share an id with an earlier entry in the archive already
	// have remap; ensure every entry has an apply decision.
	for _, e := range entries {
		if _, ok := apply[e.id]; !ok {
			apply[e.id] = true
		}
	}

	byType := map[int][]mdEntry{}
	for _, e := range entries {
		byType[e.typ] = append(byType[e.typ], e)
	}

	// existedOwned reports whether this jop id was already an owned local item
	// before we write (for Updated counting).
	existedOwned := func(id string) bool {
		local, err := st.Read().ItemByJopID(ctx, user.ID, id)
		if err != nil || local == nil {
			return false
		}
		return local.UserID == user.ID
	}

	save := func(e mdEntry) error {
		name := remap[e.id] + ".md"
		// Only preserve-id modes can update in place; additive always inserts.
		was := preserveIDs && existedOwned(e.id)
		if _, err := items.Save(ctx, user, name, e.doc.Bytes(), ""); err != nil {
			return err
		}
		if was {
			stats.Updated++
		}
		return nil
	}

	// Folders first, then resources (with their blobs), then notes, tags,
	// and note_tags. The server doesn't require parents before children,
	// but this order is tidy and matches how a human would read the
	// archive back.
	for _, e := range byType[model.JopFolder] {
		if !apply[e.id] {
			continue
		}
		remapCommon(e.doc, remap)
		if err := save(e); err != nil {
			return stats, err
		}
		stats.Folders++
	}

	for _, e := range byType[model.JopResource] {
		if !apply[e.id] {
			continue
		}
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
		if !apply[e.id] {
			continue
		}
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
		if !apply[e.id] {
			continue
		}
		remapCommon(e.doc, remap)
		if err := save(e); err != nil {
			return stats, err
		}
		stats.Tags++
	}

	for _, e := range byType[model.JopNoteTag] {
		if !apply[e.id] {
			continue
		}
		noteID, _ := e.doc.GetProp("note_id")
		tagID, _ := e.doc.GetProp("tag_id")
		newNoteID, okNote := remap[strings.ToLower(noteID)]
		newTagID, okTag := remap[strings.ToLower(tagID)]
		if !okNote || !okTag {
			stats.Skipped = append(stats.Skipped, fmt.Sprintf(
				"note_tag %s: dangling reference (note_id=%q tag_id=%q)", e.id, noteID, tagID))
			continue
		}
		// If either side was local-wins and not in remap for a skipped
		// parent, remap still has identity for preserve modes when we saw them.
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

// docUpdatedMS returns the Joplin updated_time prop as unix-ms, or 0.
func docUpdatedMS(doc *serial.Doc) int64 {
	if doc == nil {
		return 0
	}
	v, ok := doc.GetProp("updated_time")
	if !ok || v == "" {
		return 0
	}
	ms, err := serial.ParseTime(v)
	if err != nil {
		return 0
	}
	return ms
}

// itemUpdatedMS reads updated_time from a stored serialized item.
func itemUpdatedMS(it *model.Item) int64 {
	if it == nil || len(it.Content) == 0 {
		// Prefer indexed column when content is absent (meta-only rows).
		if it != nil {
			return it.JopUpdatedTime
		}
		return 0
	}
	doc, err := serial.ParseDoc(it.Content)
	if err != nil {
		return it.JopUpdatedTime
	}
	if ms := docUpdatedMS(doc); ms != 0 {
		return ms
	}
	return it.JopUpdatedTime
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
// relationship can't survive a move to a new set of item ids (and is
// never restored from JEX into live shares).
func clearShare(doc *serial.Doc) {
	if _, ok := doc.GetProp("share_id"); ok {
		doc.SetProp("share_id", "")
	}
	if _, ok := doc.GetProp("is_shared"); ok {
		doc.SetProp("is_shared", "0")
	}
}
