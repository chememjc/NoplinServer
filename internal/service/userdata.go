package service

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/serial"
	"curtisanalytical.com/noplin/internal/store"
)

// WipeStats summarizes one WipeOwnedData run.
type WipeStats struct {
	SharesDeleted     int
	MembershipsLeft   int
	ItemsDeleted      int
}

// NotebookDeleteStats summarizes a subtree notebook deletion.
type NotebookDeleteStats struct {
	FoldersDeleted int
	NotesDeleted   int
	SharesDeleted  int
}

// AccountData groups destructive account-scoped data operations: full wipe of
// owned Joplin content and recursive notebook delete. Share teardown always
// runs before item deletes so no orphan share / share_user / grant rows remain.
type AccountData struct {
	st     store.Store
	items  *Items
	shares *Shares
}

// NewAccountData wires the wipe/notebook-delete control plane.
func NewAccountData(st store.Store, items *Items, shares *Shares) *AccountData {
	return &AccountData{st: st, items: items, shares: shares}
}

// WipeOwnedData removes every Joplin item the user owns and every share they
// own or participate in as a recipient. Account credentials, 2FA, sessions and
// the user row itself are kept. Deletions go through Items.Delete so the
// change log records them for sync clients.
func (a *AccountData) WipeOwnedData(ctx context.Context, user *model.User) (*WipeStats, error) {
	if user == nil {
		return nil, fmt.Errorf("%w: nil user", ErrNotFound)
	}
	stats := &WipeStats{}

	// 1. Tear down every share this user owns (folder, publish, note-user).
	owned, err := a.st.Read().SharesByOwner(ctx, user.ID)
	if err != nil {
		return stats, fmt.Errorf("list owned shares: %w", err)
	}
	for i := range owned {
		if err := a.shares.DeleteShare(ctx, user, owned[i].ID); err != nil {
			// Already-gone is fine under concurrent unshare.
			if err != nil && !isNotFound(err) {
				return stats, fmt.Errorf("delete share %s: %w", owned[i].ID, err)
			}
		}
		stats.SharesDeleted++
	}

	// 2. Leave every membership on shares owned by others.
	memberships, err := a.st.Read().ShareUsersByUser(ctx, user.ID)
	if err != nil {
		return stats, fmt.Errorf("list memberships: %w", err)
	}
	for i := range memberships {
		if err := a.shares.Leave(ctx, user, memberships[i].ID); err != nil {
			if isNotFound(err) {
				continue
			}
			// Rejected/pending memberships may still Leave; Forbidden means
			// the row is not ours — skip rather than abort the wipe.
			if isForbidden(err) {
				continue
			}
			return stats, fmt.Errorf("leave membership %s: %w", memberships[i].ID, err)
		}
		stats.MembershipsLeft++
	}

	// 3. Delete every owned item (notes, folders, resources, tags, blobs…).
	metas, err := a.st.Read().ListItemMetas(ctx, user.ID)
	if err != nil {
		return stats, fmt.Errorf("list items: %w", err)
	}
	// Delete non-folder items first, then folders, so parent rows outlive
	// children briefly; order is cosmetic for the store (each delete is
	// independent) but keeps intermediate states less surprising.
	var folders, others []model.Item
	for _, m := range metas {
		if m.UserID != user.ID {
			continue // shared-in; leave alone
		}
		if m.JopType == model.JopFolder {
			folders = append(folders, m)
		} else {
			others = append(others, m)
		}
	}
	for _, m := range others {
		if err := a.items.Delete(ctx, user.ID, m.Name); err != nil {
			return stats, fmt.Errorf("delete %s: %w", m.Name, err)
		}
		stats.ItemsDeleted++
	}
	for _, m := range folders {
		if err := a.items.Delete(ctx, user.ID, m.Name); err != nil {
			return stats, fmt.Errorf("delete %s: %w", m.Name, err)
		}
		stats.ItemsDeleted++
	}

	// Defensive: zero the maintained size counter if anything drifted.
	u, err := a.st.Read().UserByID(ctx, user.ID)
	if err != nil {
		return stats, err
	}
	if u != nil && u.TotalSize != 0 {
		if err := a.st.WriteTx(ctx, func(q store.Q) error {
			return q.AddUserTotalSize(ctx, user.ID, -u.TotalSize)
		}); err != nil {
			return stats, fmt.Errorf("reset total size: %w", err)
		}
	}
	return stats, nil
}

// DeleteNotebookSubtree deletes an owned folder and every descendant note and
// subfolder. Folder shares on the subtree and publish/note-user shares on
// deleted notes are torn down. Resources and tags are left in place (same as
// single-note delete) unless they are not part of the notebook hierarchy.
func (a *AccountData) DeleteNotebookSubtree(ctx context.Context, user *model.User, folderJopID string) (*NotebookDeleteStats, error) {
	if user == nil {
		return nil, fmt.Errorf("%w: nil user", ErrNotFound)
	}
	folderJopID = strings.ToLower(strings.TrimSpace(folderJopID))
	if folderJopID == "" {
		return nil, fmt.Errorf("%w: empty folder id", ErrNotFound)
	}
	stats := &NotebookDeleteStats{}

	folder, err := a.st.Read().ItemByJopID(ctx, user.ID, folderJopID)
	if err != nil {
		return stats, err
	}
	if folder == nil || folder.JopType != model.JopFolder {
		return stats, fmt.Errorf("%w: notebook", ErrNotFound)
	}
	if folder.UserID != user.ID {
		return stats, fmt.Errorf("%w: not the notebook owner", ErrForbidden)
	}

	// BFS: collect owned notes and folders under this root (including root).
	type node struct {
		meta  model.Item
		depth int
	}
	var folders []node
	var notes []model.Item
	seenFolder := map[string]bool{folderJopID: true}
	queue := []node{{meta: *folder, depth: 0}}
	folders = append(folders, queue[0])

	const maxDepth = 50
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		children, err := a.st.Read().ItemMetasByJopParent(ctx, user.ID, cur.meta.JopID)
		if err != nil {
			return stats, err
		}
		for i := range children {
			ch := children[i]
			if ch.UserID != user.ID {
				continue
			}
			switch ch.JopType {
			case model.JopNote:
				notes = append(notes, ch)
			case model.JopFolder:
				if seenFolder[ch.JopID] {
					continue
				}
				// Fail closed rather than orphaning deep subtrees.
				if cur.depth+1 > maxDepth {
					return stats, fmt.Errorf("%w: notebook tree exceeds maximum depth %d", ErrShareNotAllowed, maxDepth)
				}
				seenFolder[ch.JopID] = true
				n := node{meta: ch, depth: cur.depth + 1}
				folders = append(folders, n)
				queue = append(queue, n)
			}
		}
	}

	// Tear down folder shares on every folder in the subtree before item delete.
	for _, f := range folders {
		sh, err := a.st.Read().ShareByFolder(ctx, user.ID, f.meta.JopID)
		if err != nil {
			return stats, err
		}
		if sh == nil {
			continue
		}
		if err := a.shares.DeleteShare(ctx, user, sh.ID); err != nil && !isNotFound(err) {
			return stats, fmt.Errorf("unshare folder %s: %w", f.meta.JopID, err)
		}
		stats.SharesDeleted++
	}

	// Notes first (Items.Delete cleans note-level shares).
	for _, n := range notes {
		if err := a.items.Delete(ctx, user.ID, n.Name); err != nil {
			return stats, fmt.Errorf("delete note %s: %w", n.Name, err)
		}
		stats.NotesDeleted++
	}

	// Folders deepest-first so parents are last.
	sort.Slice(folders, func(i, j int) bool {
		return folders[i].depth > folders[j].depth
	})
	for _, f := range folders {
		if err := a.items.Delete(ctx, user.ID, f.meta.Name); err != nil {
			return stats, fmt.Errorf("delete folder %s: %w", f.meta.Name, err)
		}
		stats.FoldersDeleted++
	}
	return stats, nil
}

// NotebookTitle returns the display title of an owned folder, or "" if missing.
func (a *AccountData) NotebookTitle(ctx context.Context, userID, folderJopID string) (string, error) {
	it, err := a.st.Read().ItemByJopID(ctx, userID, folderJopID)
	if err != nil || it == nil {
		return "", err
	}
	doc, err := serial.ParseDoc(it.Content)
	if err != nil {
		return it.JopID, nil
	}
	if doc.Title != "" {
		return doc.Title, nil
	}
	return it.JopID, nil
}

func isNotFound(err error) bool {
	return errors.Is(err, ErrNotFound)
}

func isForbidden(err error) bool {
	return errors.Is(err, ErrForbidden)
}
