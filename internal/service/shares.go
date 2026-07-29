package service

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"golang.org/x/crypto/bcrypt"

	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/store"
)

// shareGrantChunk bounds how many items one grant transaction touches when a
// recipient accepts a folder share.
const shareGrantChunk = 100

// bcryptCost is the work factor for publish-link password hashes.
const bcryptCost = 12

// Shares is the sharing/publishing control plane: it creates folder shares and
// note-publish links, manages recipients, and grants/revokes the user_items
// access rows those operations imply (the reconciler handles the rest as items
// change over time).
type Shares struct {
	st           store.Store
	now          func() int64
	items        *Items
	notifyInvite func(shareID, recipientEmail, inviterEmail string)
}

func NewShares(st store.Store) *Shares {
	return &Shares{st: st, now: func() int64 { return time.Now().UnixMilli() }}
}

// SetItems wires the Items service so share create/delete can stamp/unstamp
// jop_share_id on the folder subtree server-side (the step a desktop client
// performs in the real protocol). Without it, folder shares only become
// visible to recipients once a real client syncs and stamps the items.
func (s *Shares) SetItems(items *Items) { s.items = items }

// SetInviteNotifier registers a best-effort post-invite callback, invoked
// after a recipient membership commits (both the web and sync-API invite
// paths). The service calls it synchronously, once per genuinely new invite —
// never on error or duplicate paths. Implementations must not block —
// dispatch to a bounded pool — and must never fail the invite.
func (s *Shares) SetInviteNotifier(fn func(shareID, recipientEmail, inviterEmail string)) {
	s.notifyInvite = fn
}

// ShareUserView pairs a membership with its recipient's email for API output.
type ShareUserView struct {
	ShareUser model.ShareUser
	UserEmail string
}

// InvitationView is one incoming invitation: the membership plus the share and
// its owner, so a recipient can see who shared what with them.
type InvitationView struct {
	ShareUser  model.ShareUser
	Share      model.Share
	OwnerEmail string
}

// ShareInfo summarizes an item's sharing status for status indicators.
type ShareInfo struct {
	NoteShare   *model.Share // non-nil if the note is published
	FolderShare *model.Share // non-nil if the folder is shared
	Recipients  []ShareUserView
}

// CreateFolderShare shares a root folder. It is idempotent: re-sharing
// returns the existing share. Only a root folder (JopParentID == "") may be
// shared. masterKeyID (the E2EE folder key id, empty for unencrypted folders)
// is stored on the share; re-sharing with a non-empty masterKeyID that
// differs from the stored one updates it, but an empty masterKeyID never
// clears a previously stored value.
func (s *Shares) CreateFolderShare(ctx context.Context, owner *model.User, folderJopID, masterKeyID string) (*model.Share, error) {
	var out *model.Share
	err := s.st.WriteTx(ctx, func(q store.Q) error {
		item, err := q.ItemByJopID(ctx, owner.ID, folderJopID)
		if err != nil {
			return err
		}
		if item == nil {
			return fmt.Errorf("%w: folder %q", ErrNotFound, folderJopID)
		}
		// ItemByJopID is ACCESS-scoped (the user_items join), so it also
		// resolves folders this caller merely receives via someone else's
		// share. Only the owner may share an item: without this a recipient
		// could create a rival share over the owner's folder, invite third
		// parties, and keep access after the owner revokes theirs (revocation
		// matches on the owner's jop_share_id, not this one).
		if item.UserID != owner.ID {
			return fmt.Errorf("%w: only the owner may share this folder", ErrForbidden)
		}
		if item.JopType != model.JopFolder {
			return fmt.Errorf("%w: item is not a folder", ErrShareNotAllowed)
		}
		if item.JopParentID != "" {
			return fmt.Errorf("%w: only root folders can be shared", ErrShareNotAllowed)
		}
		existing, err := q.ShareByFolder(ctx, owner.ID, folderJopID)
		if err != nil {
			return err
		}
		if existing != nil {
			if masterKeyID != "" && masterKeyID != existing.MasterKeyID {
				existing.MasterKeyID = masterKeyID
				existing.UpdatedTime = s.now()
				if err := q.UpdateShare(ctx, existing); err != nil {
					return err
				}
			}
			out = existing
			return nil
		}
		now := s.now()
		share := &model.Share{
			ID: model.NewID(), OwnerID: owner.ID, ItemID: item.ID, Type: model.ShareFolder,
			FolderID: folderJopID, MasterKeyID: masterKeyID, CreatedTime: now, UpdatedTime: now,
		}
		if err := q.CreateShare(ctx, share); err != nil {
			return err
		}
		out = share
		return nil
	})
	if err != nil {
		return nil, err
	}
	// Perform the client's stamping step ourselves so a web-only share is
	// self-sufficient. Runs on the idempotent re-share path too: stamping
	// skips items already carrying the id, so re-sharing repairs a partial
	// earlier run. The share row exists either way; a stamping error is
	// surfaced so the caller can retry (by re-sharing).
	if s.items != nil {
		if err := s.items.StampFolderShare(ctx, owner, folderJopID, out.ID); err != nil {
			return out, fmt.Errorf("share created, but stamping its items failed (re-share to retry): %w", err)
		}
	}
	return out, nil
}

// PublishNote creates (or updates) a public note-publish link. It is idempotent
// per note: re-publishing updates the password/expiry. A non-empty password is
// stored as a bcrypt hash. Type-1 shares set no jop_share_id and create no
// user_items rows.
func (s *Shares) PublishNote(ctx context.Context, owner *model.User, noteJopID, password string, expiresTime int64) (*model.Share, error) {
	var hash string
	if password != "" {
		h, err := bcrypt.GenerateFromPassword([]byte(password), bcryptCost)
		if err != nil {
			return nil, err
		}
		hash = string(h)
	}
	var out *model.Share
	err := s.st.WriteTx(ctx, func(q store.Q) error {
		item, err := q.ItemByJopID(ctx, owner.ID, noteJopID)
		if err != nil {
			return err
		}
		if item == nil {
			return fmt.Errorf("%w: note %q", ErrNotFound, noteJopID)
		}
		// ItemByJopID is ACCESS-scoped, so it also resolves notes this caller
		// only receives through a folder share. Publishing makes a note
		// world-readable at an anonymous URL; only the owner may do that.
		// Without this check a read-only recipient could expose the owner's
		// note publicly, and the owner would see neither a badge nor an
		// unpublish control (ShareByNote is scoped to the owner's id).
		if item.UserID != owner.ID {
			return fmt.Errorf("%w: only the owner may publish this note", ErrForbidden)
		}
		if item.JopType != model.JopNote {
			return fmt.Errorf("%w: item is not a note", ErrShareNotAllowed)
		}
		now := s.now()
		existing, err := q.ShareByNote(ctx, owner.ID, noteJopID)
		if err != nil {
			return err
		}
		if existing != nil {
			existing.PasswordHash = hash
			existing.ExpiresTime = expiresTime
			existing.UpdatedTime = now
			if err := q.UpdateShare(ctx, existing); err != nil {
				return err
			}
			out = existing
			return nil
		}
		share := &model.Share{
			ID: model.NewID(), OwnerID: owner.ID, ItemID: item.ID, Type: model.ShareNote,
			NoteID: noteJopID, PasswordHash: hash, ExpiresTime: expiresTime,
			CreatedTime: now, UpdatedTime: now,
		}
		if err := q.CreateShare(ctx, share); err != nil {
			return err
		}
		out = share
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// DeleteShare (unshare) removes a share. Owner-only. For a folder share it
// revokes every accepted recipient's access (recording a delete per item),
// removes all memberships, then deletes the share row. For a note-publish link
// it just deletes the row.
func (s *Shares) DeleteShare(ctx context.Context, owner *model.User, shareID string) error {
	now := s.now()
	var wasFolderShare bool
	err := s.st.WriteTx(ctx, func(q store.Q) error {
		share, err := q.ShareByID(ctx, shareID)
		if err != nil {
			return err
		}
		if share == nil {
			return fmt.Errorf("%w: share %q", ErrNotFound, shareID)
		}
		if share.OwnerID != owner.ID {
			return fmt.Errorf("%w: not the share owner", ErrForbidden)
		}
		wasFolderShare = share.Type == model.ShareFolder
		if share.Type == model.ShareFolder {
			accepted, err := q.AcceptedShareUserIDs(ctx, share.ID)
			if err != nil {
				return err
			}
			for _, uid := range accepted {
				if err := revokeUserFromShare(ctx, q, share.ID, uid, now); err != nil {
					return err
				}
			}
			members, err := q.ShareUsersByShare(ctx, share.ID)
			if err != nil {
				return err
			}
			for i := range members {
				if err := q.DeleteShareUser(ctx, members[i].ID); err != nil {
					return err
				}
			}
		}
		return q.DeleteShare(ctx, share.ID)
	})
	if err != nil {
		return err
	}
	// Mirror the stamping done at share creation: clear share_id from the
	// items so their serialized form matches what a client-driven unshare
	// would produce. Access revocation already happened above (and the
	// reconciler's deleted-share branch would collapse any stragglers), so a
	// failure here degrades cosmetics, not access control — but surface it.
	if wasFolderShare && s.items != nil {
		if err := s.items.UnstampShare(ctx, shareID); err != nil {
			return fmt.Errorf("share removed, but clearing item stamps failed: %w", err)
		}
	}
	return nil
}

// AddRecipient invites a user (by email) to a folder share. Owner-only; the
// recipient must have an account; self-invites and duplicates are rejected.
func (s *Shares) AddRecipient(ctx context.Context, owner *model.User, shareID, email string, canWrite bool, masterKey string) (*model.ShareUser, error) {
	var out *model.ShareUser
	var recipientEmail string
	err := s.st.WriteTx(ctx, func(q store.Q) error {
		share, err := q.ShareByID(ctx, shareID)
		if err != nil {
			return err
		}
		if share == nil {
			return fmt.Errorf("%w: share %q", ErrNotFound, shareID)
		}
		if share.OwnerID != owner.ID {
			return fmt.Errorf("%w: not the share owner", ErrForbidden)
		}
		if share.Type != model.ShareFolder {
			return fmt.Errorf("%w: only folder shares have recipients", ErrShareNotAllowed)
		}
		recipient, err := q.UserByEmail(ctx, email)
		if err != nil {
			return err
		}
		if recipient == nil {
			return fmt.Errorf("%w: no user with email %q", ErrUnknownRecipient, email)
		}
		if recipient.ID == owner.ID {
			return fmt.Errorf("%w: cannot invite yourself", ErrShareNotAllowed)
		}
		existing, err := q.ShareUserByShareAndUser(ctx, share.ID, recipient.ID)
		if err != nil {
			return err
		}
		if existing != nil {
			return fmt.Errorf("%w: %s is already invited", ErrDuplicate, email)
		}
		now := s.now()
		su := &model.ShareUser{
			ID: model.NewID(), ShareID: share.ID, UserID: recipient.ID,
			Status: model.ShareWaiting, MasterKey: masterKey, CanWrite: canWrite,
			CreatedTime: now, UpdatedTime: now,
		}
		if err := q.CreateShareUser(ctx, su); err != nil {
			return err
		}
		out = su
		// Capture the stored address, not the caller-supplied one: UserByEmail
		// may match a normalized form, and the notification should go to the
		// address the account actually holds.
		recipientEmail = recipient.Email
		return nil
	})
	if err != nil {
		return nil, err
	}
	// Only after the membership committed: a notification for an invite that
	// rolled back would be a lie. Error and duplicate paths return above.
	if s.notifyInvite != nil {
		s.notifyInvite(shareID, recipientEmail, owner.Email)
	}
	return out, nil
}

// Respond records the invitee's accept/reject on a folder-share invitation.
// On accept it also grants the invitee access to every item currently in the
// share (paged, idempotent). Only the invitee may respond.
func (s *Shares) Respond(ctx context.Context, user *model.User, shareUserID string, accept bool) error {
	now := s.now()
	var shareID string
	err := s.st.WriteTx(ctx, func(q store.Q) error {
		su, err := q.ShareUserByID(ctx, shareUserID)
		if err != nil {
			return err
		}
		if su == nil {
			return fmt.Errorf("%w: invitation %q", ErrNotFound, shareUserID)
		}
		if su.UserID != user.ID {
			return fmt.Errorf("%w: not your invitation", ErrForbidden)
		}
		if accept {
			su.Status = model.ShareAccepted
		} else {
			su.Status = model.ShareRejected
		}
		su.UpdatedTime = now
		shareID = su.ShareID
		return q.UpdateShareUser(ctx, su)
	})
	if err != nil || !accept {
		return err
	}
	return s.grantShareItems(ctx, shareID, user.ID)
}

// grantShareItems grants userID access to every item in shareID, in chunks so
// no single transaction is unbounded. Idempotent: it only records a create
// change when a user_items row was newly inserted.
func (s *Shares) grantShareItems(ctx context.Context, shareID, userID string) error {
	items, err := s.st.Read().ItemMetasByShareID(ctx, shareID)
	if err != nil {
		return err
	}
	now := s.now()
	for start := 0; start < len(items); start += shareGrantChunk {
		end := start + shareGrantChunk
		if end > len(items) {
			end = len(items)
		}
		chunk := items[start:end]
		if err := s.st.WriteTx(ctx, func(q store.Q) error {
			for i := range chunk {
				it := &chunk[i]
				created, err := q.CreateUserItem(ctx, userID, it.ID, now)
				if err != nil {
					return err
				}
				if created {
					if err := recordChange(ctx, q, model.ChangeCreate,
						itemRef{ID: it.ID, Name: it.Name}, []string{userID}, "", now); err != nil {
						return err
					}
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

// Leave removes the invitee's own access to a folder share: it revokes the
// user_items rows (recording deletes) and deletes the membership. Invitee-only.
func (s *Shares) Leave(ctx context.Context, user *model.User, shareUserID string) error {
	now := s.now()
	return s.st.WriteTx(ctx, func(q store.Q) error {
		su, err := q.ShareUserByID(ctx, shareUserID)
		if err != nil {
			return err
		}
		if su == nil {
			return fmt.Errorf("%w: membership %q", ErrNotFound, shareUserID)
		}
		if su.UserID != user.ID {
			return fmt.Errorf("%w: not your membership", ErrForbidden)
		}
		if err := revokeUserFromShare(ctx, q, su.ShareID, su.UserID, now); err != nil {
			return err
		}
		return q.DeleteShareUser(ctx, su.ID)
	})
}

// RemoveShareUser deletes a membership on behalf of either the invitee
// (leaving) or the share owner (removing a recipient); both revoke that user's
// access to the share's items. Used by DELETE /api/share_users/{id}.
func (s *Shares) RemoveShareUser(ctx context.Context, requester *model.User, shareUserID string) error {
	now := s.now()
	return s.st.WriteTx(ctx, func(q store.Q) error {
		su, err := q.ShareUserByID(ctx, shareUserID)
		if err != nil {
			return err
		}
		if su == nil {
			return fmt.Errorf("%w: membership %q", ErrNotFound, shareUserID)
		}
		share, err := q.ShareByID(ctx, su.ShareID)
		if err != nil {
			return err
		}
		isInvitee := su.UserID == requester.ID
		isOwner := share != nil && share.OwnerID == requester.ID
		if !isInvitee && !isOwner {
			return fmt.Errorf("%w: not permitted to remove this membership", ErrForbidden)
		}
		if err := revokeUserFromShare(ctx, q, su.ShareID, su.UserID, now); err != nil {
			return err
		}
		return q.DeleteShareUser(ctx, su.ID)
	})
}

// SetRecipientMasterKey stores a sealed E2EE folder key on an existing share
// membership (owner-only). The value is the recipient-sealed master-key JSON
// produced in the owner's browser; the server never interprets it beyond the
// caller's shape check.
func (s *Shares) SetRecipientMasterKey(ctx context.Context, owner *model.User, shareUserID, masterKey string) error {
	if masterKey == "" {
		return fmt.Errorf("%w: empty sealed key", ErrShareNotAllowed)
	}
	return s.st.WriteTx(ctx, func(q store.Q) error {
		su, err := q.ShareUserByID(ctx, shareUserID)
		if err != nil {
			return err
		}
		if su == nil {
			return fmt.Errorf("%w: membership %q", ErrNotFound, shareUserID)
		}
		share, err := q.ShareByID(ctx, su.ShareID)
		if err != nil {
			return err
		}
		if share == nil || share.OwnerID != owner.ID {
			return fmt.Errorf("%w: not the share owner", ErrForbidden)
		}
		su.MasterKey = masterKey
		su.UpdatedTime = s.now()
		return q.UpdateShareUser(ctx, su)
	})
}

// SetRecipientCanWrite flips a membership's write capability (owner-only).
// It is share-type-agnostic (folder shares today; note-user shares reuse
// it). No change-log row or user_items mutation is needed: write access is
// enforced at write time by canWriteItem (service/access.go), and sync
// clients observe the flag via GET /api/share_users on their next sync.
func (s *Shares) SetRecipientCanWrite(ctx context.Context, owner *model.User, shareUserID string, canWrite bool) error {
	return s.st.WriteTx(ctx, func(q store.Q) error {
		su, err := q.ShareUserByID(ctx, shareUserID)
		if err != nil {
			return err
		}
		if su == nil {
			return fmt.Errorf("%w: membership %q", ErrNotFound, shareUserID)
		}
		share, err := q.ShareByID(ctx, su.ShareID)
		if err != nil {
			return err
		}
		if share == nil || share.OwnerID != owner.ID {
			return fmt.Errorf("%w: not the share owner", ErrForbidden)
		}
		su.CanWrite = canWrite
		su.UpdatedTime = s.now()
		return q.UpdateShareUser(ctx, su)
	})
}

// revokeUserFromShare removes every user_items row linking userID to an item in
// shareID and records a delete change for each. It does not touch the
// membership row (callers decide whether to delete it).
func revokeUserFromShare(ctx context.Context, q store.Q, shareID, userID string, now int64) error {
	metas, err := q.ItemMetasByShareAndUser(ctx, shareID, userID)
	if err != nil {
		return err
	}
	for i := range metas {
		it := &metas[i]
		deleted, err := q.DeleteUserItem(ctx, userID, it.ID)
		if err != nil {
			return err
		}
		if deleted {
			if err := recordChange(ctx, q, model.ChangeDelete,
				itemRef{ID: it.ID, Name: it.Name}, []string{userID}, shareID, now); err != nil {
				return err
			}
		}
	}
	return nil
}

// SharesFor returns the shares owned by owner.
func (s *Shares) SharesFor(ctx context.Context, owner *model.User) ([]model.Share, error) {
	return s.st.Read().SharesByOwner(ctx, owner.ID)
}

// Recipients returns the memberships of a folder share (owner-only), each with
// its recipient email.
func (s *Shares) Recipients(ctx context.Context, owner *model.User, shareID string) ([]ShareUserView, error) {
	q := s.st.Read()
	share, err := q.ShareByID(ctx, shareID)
	if err != nil {
		return nil, err
	}
	if share == nil {
		return nil, fmt.Errorf("%w: share %q", ErrNotFound, shareID)
	}
	if share.OwnerID != owner.ID {
		return nil, fmt.Errorf("%w: not the share owner", ErrForbidden)
	}
	members, err := q.ShareUsersByShare(ctx, shareID)
	if err != nil {
		return nil, err
	}
	out := make([]ShareUserView, 0, len(members))
	for i := range members {
		email := ""
		if u, err := q.UserByID(ctx, members[i].UserID); err != nil {
			return nil, err
		} else if u != nil {
			email = u.Email
		}
		out = append(out, ShareUserView{ShareUser: members[i], UserEmail: email})
	}
	return out, nil
}

// IncomingInvitations returns the folder-share invitations addressed to user
// that are still waiting or accepted, each joined with its share and owner.
func (s *Shares) IncomingInvitations(ctx context.Context, user *model.User) ([]InvitationView, error) {
	q := s.st.Read()
	memberships, err := q.ShareUsersByUser(ctx, user.ID)
	if err != nil {
		return nil, err
	}
	out := make([]InvitationView, 0, len(memberships))
	for i := range memberships {
		su := memberships[i]
		if su.Status == model.ShareRejected {
			continue
		}
		share, err := q.ShareByID(ctx, su.ShareID)
		if err != nil {
			return nil, err
		}
		if share == nil {
			continue
		}
		ownerEmail := ""
		if u, err := q.UserByID(ctx, share.OwnerID); err != nil {
			return nil, err
		} else if u != nil {
			ownerEmail = u.Email
		}
		out = append(out, InvitationView{ShareUser: su, Share: *share, OwnerEmail: ownerEmail})
	}
	return out, nil
}

// ShareInfoByJopID reports whether an item (by its Joplin id) is published as a
// note and/or shared as a folder, with the folder-share recipients. Intended
// for the web UI's status indicators.
func (s *Shares) ShareInfoByJopID(ctx context.Context, owner *model.User, jopID string) (*ShareInfo, error) {
	q := s.st.Read()
	info := &ShareInfo{}
	note, err := q.ShareByNote(ctx, owner.ID, jopID)
	if err != nil {
		return nil, err
	}
	info.NoteShare = note

	folder, err := q.ShareByFolder(ctx, owner.ID, jopID)
	if err != nil {
		return nil, err
	}
	info.FolderShare = folder
	if folder != nil {
		recips, err := s.Recipients(ctx, owner, folder.ID)
		if err != nil {
			return nil, err
		}
		info.Recipients = recips
	}
	return info, nil
}

// PublicNoteShare returns a published (type-1) note share by id for the public
// endpoint. Folder shares and unknown ids return (nil, nil).
func (s *Shares) PublicNoteShare(ctx context.Context, shareID string) (*model.Share, error) {
	share, err := s.st.Read().ShareByID(ctx, shareID)
	if err != nil {
		return nil, err
	}
	if share == nil || share.Type != model.ShareNote {
		return nil, nil
	}
	return share, nil
}

// RecipientPpk is a user's published public-key-pair (ppk), as read from their
// info.json item. The client stamps PpkID into the sealed master-key JSON and
// loads the key with KeySize, so both must be the ppk's own values, not the
// user's account id.
type RecipientPpk struct {
	UserID    string
	PpkID     string
	KeySize   int
	PublicKey string
}

// PublicKeyForEmail returns the user's published ppk (from their info.json
// item, best-effort) for the given email. A missing user is ErrNotFound; a
// missing/unparseable ppk yields zero-valued PpkID/KeySize/PublicKey.
func (s *Shares) PublicKeyForEmail(ctx context.Context, email string) (RecipientPpk, error) {
	q := s.st.Read()
	u, err := q.UserByEmail(ctx, email)
	if err != nil {
		return RecipientPpk{}, err
	}
	if u == nil {
		return RecipientPpk{}, fmt.Errorf("%w: no user with email %q", ErrNotFound, email)
	}
	content, err := q.ItemContentByOwnerName(ctx, u.ID, "info.json")
	if err != nil {
		return RecipientPpk{}, err
	}
	ppk := extractPublicKey(content)
	ppk.UserID = u.ID
	return ppk, nil
}

// extractPublicKey best-effort parses a Joplin info.json blob and returns the
// user's published key pair (info.json -> ppk.value.{id,keySize,publicKey}).
// Any absence or parse failure yields a zero-valued RecipientPpk.
func extractPublicKey(content []byte) RecipientPpk {
	if len(content) == 0 {
		return RecipientPpk{}
	}
	var info struct {
		PPK struct {
			Value struct {
				ID        string `json:"id"`
				KeySize   int    `json:"keySize"`
				PublicKey string `json:"publicKey"`
			} `json:"value"`
		} `json:"ppk"`
	}
	if err := json.Unmarshal(content, &info); err != nil {
		return RecipientPpk{}
	}
	return RecipientPpk{
		PpkID: info.PPK.Value.ID, KeySize: info.PPK.Value.KeySize, PublicKey: info.PPK.Value.PublicKey,
	}
}
