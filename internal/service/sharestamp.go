package service

import (
	"context"
	"errors"
	"fmt"
	"regexp"

	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/serial"
)

// Server-side share stamping.
//
// In the real sync protocol the DESKTOP CLIENT reacts to a new folder share by
// re-uploading every item in the folder with a `share_id` prop; the server
// merely stores the stamp (items.jop_share_id) and the reconciler fans access
// out from it. A share created and managed purely through the web UI has no
// client in the loop, so nothing ever got stamped and recipients were granted
// nothing. These helpers make the server itself perform the client's stamping
// step so web-only sharing is self-sufficient, while staying byte-compatible
// with what a real client would write (same serialized props, changed via the
// oracle-verified serial package; real clients later re-uploading the items
// see exactly the state they would have produced themselves).

const (
	// stampMaxDepth mirrors jex.maxSubtreeDepth: parent-cycle safety net for
	// the folder walk (the store does not forbid cycles).
	stampMaxDepth = 50
	// stampMaxResourceLookups caps how many 32-hex candidates scanned out of
	// note bodies are checked against the items table, bounding the work a
	// pathological note collection can cause (mirrors jex.maxResourceLookups).
	stampMaxResourceLookups = 4096
)

// stampHexRe over-matches deliberately (any 32-hex run); candidates are
// validated by an items lookup, exactly like the JEX exporter's scan.
var stampHexRe = regexp.MustCompile(`[0-9a-f]{32}`)

// StampFolderShare stamps shareID onto the folder, every descendant folder
// and note, and every resource referenced from those notes — serialized
// `share_id` prop and, through the normal Save path, the jop_share_id column,
// a change row, and a reconciler nudge per item. Idempotent: already-stamped
// items are skipped, so re-sharing repairs a partial run. Best-effort per
// item: one failing item does not stop the rest; the joined error reports
// what failed.
//
// Encrypted (E2EE) items are stamped too — share_id lives in the plaintext
// props tail — but their bodies cannot be scanned, so resources referenced
// only from encrypted notes are left for a real client to stamp.
func (s *Items) StampFolderShare(ctx context.Context, owner *model.User, folderJopID, shareID string) error {
	r := s.st.Read()
	var errs []error

	// Breadth-first folder walk, stamping notes and collecting resource
	// candidates as each folder's children are listed.
	resourceIDs := make(map[string]bool)
	visited := map[string]bool{folderJopID: true}
	queue := []string{folderJopID}

	// The shared root itself.
	if err := s.stampItemByName(ctx, owner, folderJopID+".md", shareID, nil); err != nil {
		errs = append(errs, err)
	}

	for depth := 0; len(queue) > 0 && depth < stampMaxDepth; depth++ {
		var next []string
		for _, parent := range queue {
			children, err := r.ItemMetasByJopParent(ctx, owner.ID, parent)
			if err != nil {
				errs = append(errs, fmt.Errorf("list children of %s: %w", parent, err))
				continue
			}
			for i := range children {
				c := &children[i]
				switch c.JopType {
				case model.JopFolder:
					if !visited[c.JopID] {
						visited[c.JopID] = true
						next = append(next, c.JopID)
						if err := s.stampItemByName(ctx, owner, c.Name, shareID, nil); err != nil {
							errs = append(errs, err)
						}
					}
				case model.JopNote:
					if err := s.stampItemByName(ctx, owner, c.Name, shareID, resourceIDs); err != nil {
						errs = append(errs, err)
					}
				}
			}
		}
		queue = next
	}

	// Resources referenced from the stamped notes: stamp the metadata item
	// and the raw blob (the blob is not a Joplin item — its share id can only
	// travel via Save's shareID parameter, the same way clients send it).
	looked := 0
	for rid := range resourceIDs {
		if looked >= stampMaxResourceLookups {
			errs = append(errs, fmt.Errorf("resource stamping capped at %d lookups", stampMaxResourceLookups))
			break
		}
		looked++
		meta, err := r.ItemByJopID(ctx, owner.ID, rid)
		if err != nil {
			errs = append(errs, fmt.Errorf("resource %s: %w", rid, err))
			continue
		}
		if meta == nil || meta.JopType != model.JopResource {
			continue // not a resource id after all (over-matched hex)
		}
		if err := s.stampItemByName(ctx, owner, meta.Name, shareID, nil); err != nil {
			errs = append(errs, err)
		}
		blob, err := r.ItemByName(ctx, owner.ID, ".resource/"+rid)
		if err != nil {
			errs = append(errs, fmt.Errorf("resource blob %s: %w", rid, err))
			continue
		}
		if blob != nil && blob.JopShareID != shareID {
			if _, err := s.Save(ctx, owner, blob.Name, blob.Content, shareID); err != nil {
				errs = append(errs, fmt.Errorf("stamp resource blob %s: %w", rid, err))
			}
		}
	}
	return errors.Join(errs...)
}

// UnstampShare clears shareID from every item still carrying it. Called after
// the share row and its grants are gone, so it saves each item as its own
// owner (the item owner always has write access, share or no share). Items
// whose owner can no longer see them (a removed recipient's own uploads) are
// skipped; the reconciler's deleted-share branch already collapses their
// audience. Best-effort per item.
func (s *Items) UnstampShare(ctx context.Context, shareID string) error {
	r := s.st.Read()
	metas, err := r.ItemMetasByShareID(ctx, shareID)
	if err != nil {
		return err
	}
	users := make(map[string]*model.User)
	var errs []error
	for i := range metas {
		m := &metas[i]
		u, ok := users[m.UserID]
		if !ok {
			u, err = r.UserByID(ctx, m.UserID)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			users[m.UserID] = u
		}
		if u == nil {
			continue // dangling owner reference
		}
		if model.IsJoplinItemName(m.Name) {
			if err := s.stampItemByName(ctx, u, m.Name, "", nil); err != nil {
				errs = append(errs, err)
			}
			continue
		}
		// Raw blob (".resource/<id>"): clear the column via the shareID
		// parameter, content unchanged.
		full, err := r.ItemByName(ctx, u.ID, m.Name)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if full == nil {
			continue
		}
		if _, err := s.Save(ctx, u, full.Name, full.Content, ""); err != nil {
			errs = append(errs, fmt.Errorf("unstamp blob %s: %w", m.Name, err))
		}
	}
	return errors.Join(errs...)
}

// stampItemByName rewrites one serialized item's share props and saves it as
// `as` (the acting user, who must have write access via the normal Save
// rules). shareID == "" clears the stamp. When collectResources is non-nil
// and the item is a plaintext note, 32-hex resource candidates from its body
// are added to the set. Items already in the desired state are not rewritten.
func (s *Items) stampItemByName(ctx context.Context, as *model.User, name, shareID string, collectResources map[string]bool) error {
	full, err := s.st.Read().ItemByName(ctx, as.ID, name)
	if err != nil {
		return fmt.Errorf("read %s: %w", name, err)
	}
	if full == nil {
		return nil // vanished or not visible to the acting user; skip
	}
	doc, err := serial.ParseDoc(full.Content)
	if err != nil {
		return fmt.Errorf("parse %s: %w", name, err)
	}
	if collectResources != nil && full.JopType == model.JopNote && !full.JopEncryptionApplied {
		for _, id := range stampHexRe.FindAllString(doc.Body, -1) {
			if len(collectResources) >= stampMaxResourceLookups {
				break
			}
			collectResources[id] = true
		}
	}

	changed := false
	if cur, _ := doc.GetProp("share_id"); cur != shareID {
		doc.SetProp("share_id", shareID)
		changed = true
	}
	// is_shared is a plaintext-item prop. Never touch it on an encrypted
	// item: the E2EE keep-list doesn't include it, and clients that DO emit
	// it in an E2EE tail always emit it empty — writing "1" there would
	// diverge from what a client re-serializing the item produces.
	if !full.JopEncryptionApplied {
		wantShared := "0"
		if shareID != "" {
			wantShared = "1"
		}
		if cur, ok := doc.GetProp("is_shared"); ok && cur != wantShared {
			doc.SetProp("is_shared", wantShared)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	// Bump the serialized updated_time like a client performing this write
	// would: other clients decide re-download by this prop, and a stale value
	// would let the owner's desktop keep (and later re-upload) an unstamped
	// copy.
	if _, ok := doc.GetProp("updated_time"); ok {
		doc.SetProp("updated_time", serial.FormatTime(s.now()))
	}
	if _, err := s.Save(ctx, as, name, doc.Bytes(), ""); err != nil {
		return fmt.Errorf("stamp %s: %w", name, err)
	}
	return nil
}
