package jex

import (
	"context"
	"fmt"
	"regexp"

	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/serial"
	"curtisanalytical.com/noplin/internal/store"
)

// scanHexRe matches a 32-char lowercase-hex Joplin id, used to find resource
// references (":/<id>") inside note bodies. A stray match that does not resolve
// to an accessible resource is simply ignored, so over-matching is harmless.
var scanHexRe = regexp.MustCompile(`[0-9a-f]{32}`)

// maxSubtreeDepth bounds the folder BFS. A jop_parent_id cycle is already
// stopped by the visited set; this cap is a second, defensive guard so a
// pathological hierarchy can never make the walk run unbounded.
const maxSubtreeDepth = 50

// OwnedMetas returns the metas of items the user actually owns (meta.UserID ==
// userID), excluding items merely shared into the account.
func OwnedMetas(ctx context.Context, q store.Q, userID string) ([]model.Item, error) {
	all, err := q.ListItemMetas(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("jex: list items: %w", err)
	}
	var out []model.Item
	for _, m := range all {
		if m.UserID == userID {
			out = append(out, m)
		}
	}
	return out, nil
}

// SharedMetas returns the metas of items shared INTO the account (owned by
// someone else, visible through a user_items grant).
func SharedMetas(ctx context.Context, q store.Q, userID string) ([]model.Item, error) {
	all, err := q.ListItemMetas(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("jex: list items: %w", err)
	}
	var out []model.Item
	for _, m := range all {
		if m.UserID != userID {
			out = append(out, m)
		}
	}
	return out, nil
}

// SubtreeMetas returns the metas needed to export the folder identified by
// folderJopID together with everything under it: the folder itself, every
// descendant folder and note (BFS over jop_parent_id), the resources those
// notes link to, and the tags/note_tags that apply to those notes. All reads
// are access-scoped to userID. The returned slice is deduped by jop id and
// ordered deterministically: BFS folders/notes first, then resources, tags and
// note_tags. Returns an empty slice when the folder is not visible.
func SubtreeMetas(ctx context.Context, q store.Q, userID, folderJopID string) ([]model.Item, error) {
	folder, err := q.ItemByJopID(ctx, userID, folderJopID)
	if err != nil {
		return nil, fmt.Errorf("jex: read folder %s: %w", folderJopID, err)
	}
	if folder == nil || folder.JopType != model.JopFolder {
		return nil, nil
	}

	seen := map[string]bool{}
	var out []model.Item
	// noteJopIDs tracks the notes collected in the subtree, so the tags pass can
	// keep only the note_tags that point at one of them.
	noteJopIDs := map[string]bool{}

	add := func(it model.Item) bool {
		if it.JopID == "" || seen[it.JopID] {
			return false
		}
		seen[it.JopID] = true
		out = append(out, it)
		return true
	}

	// Include the folder's own meta (strip content; ExportItems re-reads by name).
	add(model.Item{ID: folder.ID, UserID: folder.UserID, Name: folder.Name,
		JopID: folder.JopID, JopParentID: folder.JopParentID, JopShareID: folder.JopShareID,
		JopType: folder.JopType, JopEncryptionApplied: folder.JopEncryptionApplied,
		ContentSize: folder.ContentSize, JopUpdatedTime: folder.JopUpdatedTime,
		CreatedTime: folder.CreatedTime, UpdatedTime: folder.UpdatedTime})

	// BFS over child items keyed by folder jop id. The visited set (of folder
	// jop ids enqueued) plus the depth cap guard against jop_parent_id cycles.
	type node struct {
		jopID string
		depth int
	}
	queue := []node{{jopID: folderJopID, depth: 0}}
	visited := map[string]bool{folderJopID: true}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if cur.depth >= maxSubtreeDepth {
			continue
		}
		children, err := q.ItemMetasByJopParent(ctx, userID, cur.jopID)
		if err != nil {
			return nil, fmt.Errorf("jex: list children of %s: %w", cur.jopID, err)
		}
		for i := range children {
			ch := children[i]
			add(ch)
			if ch.JopType == model.JopNote {
				noteJopIDs[ch.JopID] = true
			}
			if ch.JopType == model.JopFolder && !visited[ch.JopID] {
				visited[ch.JopID] = true
				queue = append(queue, node{jopID: ch.JopID, depth: cur.depth + 1})
			}
		}
	}

	// Resource pass: scan each collected note's full content for 32-hex ids and
	// pull in any that resolve to an accessible resource item. checked memoizes
	// every candidate (hit or miss) so a body stuffed with hex tokens costs at
	// most one lookup per DISTINCT token, and maxResourceLookups caps the total
	// so a crafted giant note cannot amplify into unbounded DB round-trips
	// (legitimate notes reference nowhere near that many resources; anything
	// beyond the cap is simply not auto-included).
	const maxResourceLookups = 4096
	checked := map[string]bool{}
	lookups := 0
	for jopID := range noteJopIDs {
		note, err := q.ItemByJopID(ctx, userID, jopID)
		if err != nil {
			return nil, fmt.Errorf("jex: read note %s: %w", jopID, err)
		}
		if note == nil {
			continue
		}
		for _, cand := range scanHexRe.FindAllString(string(note.Content), -1) {
			if seen[cand] || checked[cand] || lookups >= maxResourceLookups {
				continue
			}
			checked[cand] = true
			lookups++
			res, err := q.ItemByJopID(ctx, userID, cand)
			if err != nil {
				return nil, fmt.Errorf("jex: read resource %s: %w", cand, err)
			}
			if res != nil && res.JopType == model.JopResource {
				add(*res)
			}
		}
	}

	// Tags pass: keep note_tags whose note_id is in the subtree and pull in the
	// tags they reference. note_tag metas come from the full list (no dedicated
	// store query), read one at a time for their note_id/tag_id props.
	all, err := q.ListItemMetas(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("jex: list items: %w", err)
	}
	var tags, noteTags []model.Item
	// queued tracks jop ids already appended to the tail slices, so the same tag
	// referenced by several note_tags is only pulled in once. Global dedup still
	// happens in add.
	queued := map[string]bool{}
	for i := range all {
		m := all[i]
		if m.JopType != model.JopNoteTag {
			continue
		}
		nt, err := q.ItemByName(ctx, userID, m.Name)
		if err != nil {
			return nil, fmt.Errorf("jex: read note_tag %s: %w", m.Name, err)
		}
		if nt == nil {
			continue
		}
		doc, err := serial.ParseDoc(nt.Content)
		if err != nil {
			continue // malformed note_tag: skip rather than abort
		}
		noteID, _ := doc.GetProp("note_id")
		if !noteJopIDs[noteID] {
			continue
		}
		if !queued[m.JopID] {
			queued[m.JopID] = true
			noteTags = append(noteTags, m)
		}
		tagID, _ := doc.GetProp("tag_id")
		if tagID == "" || queued[tagID] {
			continue
		}
		tag, err := q.ItemByJopID(ctx, userID, tagID)
		if err != nil {
			return nil, fmt.Errorf("jex: read tag %s: %w", tagID, err)
		}
		if tag != nil && tag.JopType == model.JopTag {
			queued[tagID] = true
			tags = append(tags, *tag)
		}
	}
	// Emit tags before note_tags for a deterministic tail order.
	for _, t := range tags {
		add(t)
	}
	for _, nt := range noteTags {
		add(nt)
	}
	return out, nil
}
