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

// secretSealPrefix marks a publish-link password stored sealed with the server
// key (AES-GCM via the injected SecretSealer). A value without the prefix is a
// legacy cleartext row written before sealing existed; the empty string is no
// password.
const secretSealPrefix = "enc:"

// SecretSealer seals and unseals a short secret with the server key. It is
// satisfied by *service.TwoFA (EncryptSecret/DecryptSecret), reused here so a
// publish-link password is not stored as recoverable cleartext at rest.
type SecretSealer interface {
	EncryptSecret(plaintext string) (string, error)
	DecryptSecret(ciphertext string) (string, error)
}

// Shares is the sharing/publishing control plane: it creates folder shares and
// note-publish links, manages recipients, and grants/revokes the user_items
// access rows those operations imply (the reconciler handles the rest as items
// change over time).
type Shares struct {
	st           store.Store
	now          func() int64
	items        *Items
	notifyInvite func(shareID, recipientEmail, inviterEmail string)
	sealer       SecretSealer
}

func NewShares(st store.Store) *Shares {
	return &Shares{st: st, now: func() int64 { return time.Now().UnixMilli() }}
}

// SetSecretSealer wires the server-key cipher used to seal recoverable
// publish-link passwords at rest. Wire it only on the web-facing Shares (the
// sync API never stores plaintext), so a nil sealer means "store as-is".
func (s *Shares) SetSecretSealer(c SecretSealer) { s.sealer = c }

// sealSecret encodes a recoverable password for storage: sealed with the
// "enc:" prefix when a sealer is wired, else left as-is (legacy behavior).
func (s *Shares) sealSecret(plain string) (string, error) {
	if plain == "" || s.sealer == nil {
		return plain, nil
	}
	enc, err := s.sealer.EncryptSecret(plain)
	if err != nil {
		return "", err
	}
	return secretSealPrefix + enc, nil
}

// RevealPassword decodes a stored publish-link password for owner display:
// "" stays empty, an "enc:" value is unsealed, and any other value is treated
// as a legacy cleartext row. A decrypt failure (e.g. the server key changed)
// surfaces as an error rather than leaking ciphertext.
func (s *Shares) RevealPassword(stored string) (string, error) {
	switch {
	case stored == "":
		return "", nil
	case len(stored) >= len(secretSealPrefix) && stored[:len(secretSealPrefix)] == secretSealPrefix:
		if s.sealer == nil {
			return "", fmt.Errorf("cannot reveal sealed password: no server key configured")
		}
		return s.sealer.DecryptSecret(stored[len(secretSealPrefix):])
	default:
		return stored, nil
	}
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

// NoteShareView is one publish link on a note as seen by a viewer: the share,
// who created it, and whether the viewer is that publisher.
type NoteShareView struct {
	Share          model.Share
	PublisherEmail string
	Own            bool
}

// ShareInfo summarizes an item's sharing status for status indicators.
type ShareInfo struct {
	NoteShare *model.Share // non-nil if the VIEWER published the note
	// NoteShares lists every publish link visible to the viewer: for the
	// note's owner, all of them (including recipient-created links, so the
	// owner can see and tear them down); for anyone else, just their own.
	NoteShares  []NoteShareView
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
// storePlaintext controls whether the password is retained recoverably (for
// the web owner's later "reveal"). The web publish path passes true; the sync
// API passes false, so a Joplin client that publishes with a password keeps
// only the bcrypt hash and is never silently opted into cleartext-at-rest.
func (s *Shares) PublishNote(ctx context.Context, owner *model.User, noteJopID, password string, expiresTime int64, allowAnonymousEdit, storePlaintext bool) (*model.Share, error) {
	var hash string
	if password != "" {
		h, err := bcrypt.GenerateFromPassword([]byte(password), bcryptCost)
		if err != nil {
			return nil, err
		}
		hash = string(h)
	}
	plain := ""
	if storePlaintext {
		sealed, err := s.sealSecret(password)
		if err != nil {
			return nil, err
		}
		plain = sealed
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
		// world-readable at an anonymous URL, so a non-owner may do it ONLY
		// when the folder share covering the note explicitly opts in
		// (allow_recipient_publish) and the caller is an accepted recipient.
		// The publish row is then OWNED BY THE RECIPIENT (idempotency via
		// ShareByNote is per-publisher, so an owner link and a recipient link
		// may coexist for the same note); revocation hooks tear recipient
		// links down when their access ends, and the public page fails closed
		// regardless because its note read is access-scoped as the publisher.
		if item.UserID != owner.ID {
			if item.JopEncryptionApplied {
				return fmt.Errorf("%w: encrypted notes cannot be published", ErrShareNotAllowed)
			}
			if item.JopShareID == "" {
				return fmt.Errorf("%w: only the owner may publish this note", ErrForbidden)
			}
			fs, err := q.ShareByID(ctx, item.JopShareID)
			if err != nil {
				return err
			}
			if fs == nil || fs.Type != model.ShareFolder {
				return fmt.Errorf("%w: only the owner may publish this note", ErrForbidden)
			}
			if !fs.AllowRecipientPublish {
				return fmt.Errorf("%w: the notebook owner has not allowed recipients to publish", ErrForbidden)
			}
			su, err := q.ShareUserByShareAndUser(ctx, fs.ID, owner.ID)
			if err != nil {
				return err
			}
			if su == nil || su.Status != model.ShareAccepted {
				return fmt.Errorf("%w: only accepted recipients may publish", ErrForbidden)
			}
			// Exposing a note to anonymous PUBLIC writes is a decision only the
			// note's owner may make — it turns "recipients may publish" (a read
			// exposure the owner opted into) into "any anonymous visitor may
			// rewrite my note", which the owner never opted into, and it would
			// let even a read-only recipient obtain writes to the owner's note.
			// Recipients may publish (read); only the owner may allow anonymous
			// editing.
			if allowAnonymousEdit {
				return fmt.Errorf("%w: only the note's owner may allow anonymous editing", ErrForbidden)
			}
		}
		if item.JopType != model.JopNote {
			return fmt.Errorf("%w: item is not a note", ErrShareNotAllowed)
		}
		// The anonymous-edit page needs server-readable plaintext to render
		// the textarea; an encrypted note could only ever be corrupted by it.
		if allowAnonymousEdit && item.JopEncryptionApplied {
			return fmt.Errorf("%w: encrypted notes cannot be opened for anonymous editing", ErrShareNotAllowed)
		}
		now := s.now()
		existing, err := q.ShareByNote(ctx, owner.ID, noteJopID)
		if err != nil {
			return err
		}
		if existing != nil {
			existing.PasswordHash = hash
			// PasswordPlain mirrors the credential for owner display only; an
			// empty password clears both, so "republish without password"
			// still removes protection entirely.
			existing.PasswordPlain = plain
			existing.ExpiresTime = expiresTime
			existing.AllowAnonymousEdit = allowAnonymousEdit
			// Publishing is an explicit "make this live" action, so it clears
			// any prior suspension rather than silently keeping the link dark.
			existing.Suspended = false
			existing.UpdatedTime = now
			if err := q.UpdateShare(ctx, existing); err != nil {
				return err
			}
			out = existing
			return nil
		}
		share := &model.Share{
			ID: model.NewID(), OwnerID: owner.ID, ItemID: item.ID, Type: model.ShareNote,
			NoteID: noteJopID, PasswordHash: hash, PasswordPlain: plain,
			ExpiresTime: expiresTime, AllowAnonymousEdit: allowAnonymousEdit,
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

// DeleteShare (unshare) removes a share. For a folder share (strictly
// owner-only) it revokes every accepted recipient's access (recording a
// delete per item), tears down any publish links recipients created inside
// it, removes all memberships, then deletes the share row. For a note-publish
// link it deletes the row (and its anonymous-edit backup); the NOTE's owner
// may always do this too, so an owner can kill a recipient-created public
// link over their own note.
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
			ok := false
			if share.Type == model.ShareNote {
				it, err := q.ItemMetaByID(ctx, share.ItemID)
				if err != nil {
					return err
				}
				ok = it != nil && it.UserID == owner.ID
			}
			if !ok {
				return fmt.Errorf("%w: not the share owner", ErrForbidden)
			}
		}
		wasFolderShare = share.Type == model.ShareFolder
		if share.Type == model.ShareNote {
			if err := q.ShareEditBackupDelete(ctx, share.ID); err != nil {
				return err
			}
		}
		// A web-only note-user share carries memberships but no user_items,
		// stamps or backups — just remove the membership rows with it.
		if share.Type == model.ShareNoteUser {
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
		if share.Type == model.ShareFolder {
			accepted, err := q.AcceptedShareUserIDs(ctx, share.ID)
			if err != nil {
				return err
			}
			for _, uid := range accepted {
				// Order matters: recipient publish links are found via the
				// items' share stamps, which UnstampShare clears after this
				// transaction commits.
				if err := revokeRecipientPublishes(ctx, q, share.ID, uid); err != nil {
					return err
				}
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
		// Only folder-share invitations have an accept/reject step. Note-user
		// memberships (type 100) are created accepted and never granted items
		// — without this guard an accept would run grantShareItems, which is
		// a no-op only by coincidence (nothing is stamped); make the
		// exclusion structural.
		share, err := q.ShareByID(ctx, su.ShareID)
		if err != nil {
			return err
		}
		if share == nil || share.Type != model.ShareFolder {
			return fmt.Errorf("%w: not a folder-share invitation", ErrShareNotAllowed)
		}
		if accept {
			su.Status = model.ShareAccepted
		} else {
			su.Status = model.ShareRejected
			// Cheap and defensive: a user who was accepted and published, then
			// re-responds with a reject, loses those links with the access.
			if err := revokeRecipientPublishes(ctx, q, su.ShareID, su.UserID); err != nil {
				return err
			}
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
		if err := revokeRecipientPublishes(ctx, q, su.ShareID, su.UserID); err != nil {
			return err
		}
		if err := revokeUserFromShare(ctx, q, su.ShareID, su.UserID, now); err != nil {
			return err
		}
		if err := q.DeleteShareUser(ctx, su.ID); err != nil {
			return err
		}
		return reapEmptyNoteUserShare(ctx, q, su.ShareID)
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
		if err := revokeRecipientPublishes(ctx, q, su.ShareID, su.UserID); err != nil {
			return err
		}
		if err := revokeUserFromShare(ctx, q, su.ShareID, su.UserID, now); err != nil {
			return err
		}
		if err := q.DeleteShareUser(ctx, su.ID); err != nil {
			return err
		}
		return reapEmptyNoteUserShare(ctx, q, su.ShareID)
	})
}

// reapEmptyNoteUserShare deletes a note-user (type 100) share whose last
// membership just went away, so an unshared note stops looking "shared with
// others". Folder and publish shares are left alone (an empty folder share is
// a valid state).
func reapEmptyNoteUserShare(ctx context.Context, q store.Q, shareID string) error {
	share, err := q.ShareByID(ctx, shareID)
	if err != nil || share == nil || share.Type != model.ShareNoteUser {
		return err
	}
	members, err := q.ShareUsersByShare(ctx, shareID)
	if err != nil {
		return err
	}
	if len(members) == 0 {
		return q.DeleteShare(ctx, shareID)
	}
	return nil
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

// revokeRecipientPublishes deletes every publish (type 1) share userID created
// for a note currently stamped into folder share fsID, along with any
// anonymous-edit backups. Runs inside the caller's transaction. Called
// whenever the user's participation in fsID ends (leave, removal, rejection,
// share deletion) or the owner turns recipient publishing off — a recipient's
// public links must not outlive the access that justified them. Defense in
// depth: even a missed row fails closed at the public page, whose note read
// is access-scoped as the publisher.
func revokeRecipientPublishes(ctx context.Context, q store.Q, fsID, userID string) error {
	owned, err := q.SharesByOwner(ctx, userID)
	if err != nil {
		return err
	}
	for i := range owned {
		if owned[i].Type != model.ShareNote {
			continue
		}
		it, err := q.ItemMetaByID(ctx, owned[i].ItemID)
		if err != nil {
			return err
		}
		if it != nil && it.JopShareID == fsID && it.UserID != userID {
			if err := q.ShareEditBackupDelete(ctx, owned[i].ID); err != nil {
				return err
			}
			if err := q.DeleteShare(ctx, owned[i].ID); err != nil {
				return err
			}
		}
	}
	return nil
}

// SetAllowRecipientPublish toggles recipient publishing on a folder share
// (owner-only). Turning it OFF also revokes every publish link a recipient
// created inside the share — the permission's removal must fail closed, not
// leave existing public links standing.
func (s *Shares) SetAllowRecipientPublish(ctx context.Context, owner *model.User, shareID string, allow bool) error {
	return s.st.WriteTx(ctx, func(q store.Q) error {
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
			return fmt.Errorf("%w: only folder shares have recipient publishing", ErrShareNotAllowed)
		}
		share.AllowRecipientPublish = allow
		share.UpdatedTime = s.now()
		if err := q.UpdateShare(ctx, share); err != nil {
			return err
		}
		if !allow {
			members, err := q.ShareUsersByShare(ctx, share.ID)
			if err != nil {
				return err
			}
			for i := range members {
				if err := revokeRecipientPublishes(ctx, q, share.ID, members[i].UserID); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// SetSuspended pauses or resumes a share. Suspension is a read-time gate —
// recipients (type 100) and public visitors (type 1) are denied as if the
// share did not exist — so no membership or item rows are touched and resume
// is instant. Folder shares are excluded: their access materializes into
// synced user_items rows, which a read-time flag would not revoke.
func (s *Shares) SetSuspended(ctx context.Context, owner *model.User, shareID string, suspended bool) error {
	return s.st.WriteTx(ctx, func(q store.Q) error {
		share, err := q.ShareByID(ctx, shareID)
		if err != nil {
			return err
		}
		if share == nil {
			return fmt.Errorf("%w: share %q", ErrNotFound, shareID)
		}
		// Suspend is a self-service control on your OWN share: only the share's
		// owner may pause/resume it. A note owner wanting to halt a
		// recipient-created publish link uses the durable controls instead
		// (DeleteShare, or revoking allow_recipient_publish) — a pause there
		// would not be durable, since the recipient could re-publish to clear
		// it. Keeping this owner-only removes that confusing, non-durable case.
		if share.OwnerID != owner.ID {
			return fmt.Errorf("%w: not the share owner", ErrForbidden)
		}
		if share.Type != model.ShareNoteUser && share.Type != model.ShareNote {
			return fmt.Errorf("%w: only note shares and publish links can be suspended", ErrShareNotAllowed)
		}
		if share.Suspended == suspended {
			return nil // idempotent: no write, no updated_time churn
		}
		share.Suspended = suspended
		share.UpdatedTime = s.now()
		return q.UpdateShare(ctx, share)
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

// SharesFor returns the shares owned by owner, as exposed to the sync API.
// Web-only note-user shares (type 100) are filtered out: they are a Noplin
// extension that must never appear on the Joplin wire (GET /api/shares).
func (s *Shares) SharesFor(ctx context.Context, owner *model.User) ([]model.Share, error) {
	all, err := s.st.Read().SharesByOwner(ctx, owner.ID)
	if err != nil {
		return nil, err
	}
	out := all[:0]
	for i := range all {
		if all[i].Type != model.ShareNoteUser {
			out = append(out, all[i])
		}
	}
	return out, nil
}

// FolderRecipients is Recipients restricted to FOLDER shares, for the sync
// API: a non-folder (web-only note-user) share id returns ErrNotFound so its
// membership never crosses the wire, matching how an unknown id answers.
func (s *Shares) FolderRecipients(ctx context.Context, owner *model.User, shareID string) ([]ShareUserView, error) {
	sh, err := s.st.Read().ShareByID(ctx, shareID)
	if err != nil {
		return nil, err
	}
	if sh == nil || sh.Type != model.ShareFolder {
		return nil, fmt.Errorf("%w: share %q", ErrNotFound, shareID)
	}
	return s.Recipients(ctx, owner, shareID)
}

// Recipients returns the memberships of a share (owner-only), each with its
// recipient email. Type-agnostic: the web UI uses it for both folder and
// note-user shares. The sync API must use FolderRecipients instead.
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
		// Folder shares only: this single filter covers all three surfaces
		// fed from here — both halves of GET /api/shares, GET
		// /api/share_users, and the web notebooks invitations panel. Web-only
		// note-user shares (type 100) must never look like folder
		// invitations anywhere.
		if share == nil || share.Type != model.ShareFolder {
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

	// The note's OWNER additionally sees every publish link over their item,
	// including recipient-created ones. The ItemID filter is the
	// authorization: jop ids can collide across accounts (export/import), so
	// only shares pointing at the viewer's own item row qualify.
	if item, err := q.ItemByJopID(ctx, owner.ID, jopID); err != nil {
		return nil, err
	} else if item != nil && item.UserID == owner.ID && item.JopType == model.JopNote {
		all, err := q.NoteSharesByJopID(ctx, jopID)
		if err != nil {
			return nil, err
		}
		for i := range all {
			if all[i].ItemID != item.ID {
				continue
			}
			v := NoteShareView{Share: all[i], Own: all[i].OwnerID == owner.ID}
			if u, err := q.UserByID(ctx, all[i].OwnerID); err != nil {
				return nil, err
			} else if u != nil {
				v.PublisherEmail = u.Email
			}
			info.NoteShares = append(info.NoteShares, v)
		}
	} else if note != nil {
		info.NoteShares = []NoteShareView{{Share: *note, PublisherEmail: owner.Email, Own: true}}
	}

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

// MayPublish reports whether user may publish the note with the given jop id:
// the owner always may; an accepted recipient may when the covering folder
// share opts in and the note is not encrypted. It mirrors PublishNote's
// checks without writing, for the web UI's publish-form visibility.
func (s *Shares) MayPublish(ctx context.Context, user *model.User, jopID string) (bool, error) {
	q := s.st.Read()
	item, err := q.ItemByJopID(ctx, user.ID, jopID)
	if err != nil || item == nil {
		return false, err
	}
	return s.mayPublishItem(ctx, q, user.ID, item)
}

// mayPublishItem is MayPublish given an already-resolved item: the owner may
// always; an accepted recipient of the covering folder share may when it opts
// in and the note is unencrypted. Taking the item (rather than re-resolving a
// jop id) lets the serve path re-check permission against the exact item a
// publish share points at.
func (s *Shares) mayPublishItem(ctx context.Context, q store.Q, userID string, item *model.Item) (bool, error) {
	if item.JopType != model.JopNote {
		return false, nil
	}
	if item.UserID == userID {
		return true, nil
	}
	if item.JopEncryptionApplied || item.JopShareID == "" {
		return false, nil
	}
	fs, err := q.ShareByID(ctx, item.JopShareID)
	if err != nil {
		return false, err
	}
	if fs == nil || fs.Type != model.ShareFolder || !fs.AllowRecipientPublish {
		return false, nil
	}
	su, err := q.ShareUserByShareAndUser(ctx, fs.ID, userID)
	if err != nil {
		return false, err
	}
	return su != nil && su.Status == model.ShareAccepted, nil
}

// ServableNote resolves the note a publish (type-1) share currently serves,
// re-validating the share's right to serve it, or (nil, nil) if the link must
// 404. It keys off the share's IMMUTABLE ItemID — never a re-resolution by jop
// id, which is access-scoped and ambiguous across accounts (a publisher owning
// a decoy item with the same jop id could otherwise steer the link onto
// another owner's note). The jop-id-match guard invalidates a link whose item
// was later re-stamped, and recipient publishes are re-checked against the
// live permission so a link cannot outlive the access that justified it.
func (s *Shares) ServableNote(ctx context.Context, share *model.Share) (*model.Item, error) {
	q := s.st.Read()
	it, err := q.ItemByID(ctx, share.ItemID)
	if err != nil || it == nil {
		return nil, err
	}
	if it.JopType != model.JopNote || it.JopID != share.NoteID {
		return nil, nil
	}
	if it.UserID != share.OwnerID {
		ok, err := s.mayPublishItem(ctx, q, share.OwnerID, it)
		if err != nil || !ok {
			return nil, err
		}
	}
	return it, nil
}

// ShareNoteWithUser shares a single note with another account (web-only,
// model.ShareNoteUser). Owner-only; the recipient must exist; encrypted notes
// are refused (the web cannot render them for the recipient); the membership
// is created ACCEPTED — there is no invite step, the note simply appears in
// the recipient's web UI. Deliberately NO user_items rows, NO item share_id
// stamping and NO change rows: any of those would leak the note into the
// recipient's sync stream, and these shares must stay off the Joplin wire.
func (s *Shares) ShareNoteWithUser(ctx context.Context, owner *model.User, noteJopID, email string, canWrite bool) (*model.ShareUser, error) {
	var out *model.ShareUser
	err := s.st.WriteTx(ctx, func(q store.Q) error {
		item, err := q.ItemByJopID(ctx, owner.ID, noteJopID)
		if err != nil {
			return err
		}
		if item == nil {
			return fmt.Errorf("%w: note %q", ErrNotFound, noteJopID)
		}
		// Access-scoped read: a folder-share recipient resolves the owner's
		// note here too, and must not be able to re-share it.
		if item.UserID != owner.ID {
			return fmt.Errorf("%w: only the owner may share this note", ErrForbidden)
		}
		if item.JopType != model.JopNote {
			return fmt.Errorf("%w: item is not a note", ErrShareNotAllowed)
		}
		if item.JopEncryptionApplied {
			return fmt.Errorf("%w: encrypted notes cannot be shared through the web UI", ErrShareNotAllowed)
		}
		recipient, err := q.UserByEmail(ctx, email)
		if err != nil {
			return err
		}
		if recipient == nil {
			return fmt.Errorf("%w: no user with email %q", ErrUnknownRecipient, email)
		}
		if recipient.ID == owner.ID {
			return fmt.Errorf("%w: cannot share a note with yourself", ErrShareNotAllowed)
		}
		now := s.now()
		// Find-or-create the note's type-100 share row (one per note).
		var share *model.Share
		owned, err := q.SharesByOwner(ctx, owner.ID)
		if err != nil {
			return err
		}
		for i := range owned {
			if owned[i].Type == model.ShareNoteUser && owned[i].NoteID == noteJopID {
				share = &owned[i]
				break
			}
		}
		if share == nil {
			share = &model.Share{
				ID: model.NewID(), OwnerID: owner.ID, ItemID: item.ID,
				Type: model.ShareNoteUser, NoteID: noteJopID,
				CreatedTime: now, UpdatedTime: now,
			}
			if err := q.CreateShare(ctx, share); err != nil {
				return err
			}
		}
		existing, err := q.ShareUserByShareAndUser(ctx, share.ID, recipient.ID)
		if err != nil {
			return err
		}
		if existing != nil {
			return fmt.Errorf("%w: %s already has this note", ErrDuplicate, email)
		}
		su := &model.ShareUser{
			ID: model.NewID(), ShareID: share.ID, UserID: recipient.ID,
			Status: model.ShareAccepted, CanWrite: canWrite,
			CreatedTime: now, UpdatedTime: now,
		}
		if err := q.CreateShareUser(ctx, su); err != nil {
			return err
		}
		out = su
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// NoteShareForViewer returns the note-user share granting viewer access to a
// note jop id, with the viewer's accepted membership ((nil, nil, nil) when no
// grant exists). The web note handlers use it as the fallback access path.
func (s *Shares) NoteShareForViewer(ctx context.Context, viewerID, noteJopID string) (*model.Share, *model.ShareUser, error) {
	return s.st.Read().NoteShareForViewer(ctx, viewerID, noteJopID)
}

// NoteUserShare returns the owner's note-user share over a note, with its
// recipients, or (nil, nil, nil) when the note is not shared with anyone.
func (s *Shares) NoteUserShare(ctx context.Context, owner *model.User, noteJopID string) (*model.Share, []ShareUserView, error) {
	owned, err := s.st.Read().SharesByOwner(ctx, owner.ID)
	if err != nil {
		return nil, nil, err
	}
	for i := range owned {
		if owned[i].Type == model.ShareNoteUser && owned[i].NoteID == noteJopID {
			recips, err := s.Recipients(ctx, owner, owned[i].ID)
			if err != nil {
				return nil, nil, err
			}
			return &owned[i], recips, nil
		}
	}
	return nil, nil, nil
}

// PublicNoteShare returns a published (type-1) note share by id for the public
// endpoint. Folder shares, unknown ids, suspended links, and expired links
// return (nil, nil). This is the single chokepoint for every anonymous type-1
// entry point (public page, unlock, resource, anonymous edit, and the
// no-session API GET), so the suspend/expiry gates here cover all of them at
// once — a paused or expired link is indistinguishable from a non-existent one
// to a visitor.
func (s *Shares) PublicNoteShare(ctx context.Context, shareID string) (*model.Share, error) {
	share, err := s.st.Read().ShareByID(ctx, shareID)
	if err != nil {
		return nil, err
	}
	if share == nil || share.Type != model.ShareNote || share.Suspended {
		return nil, nil
	}
	if share.ExpiresTime > 0 {
		now := time.Now().UnixMilli()
		if now >= share.ExpiresTime {
			return nil, nil
		}
	}
	return share, nil
}

// IsExpiredPublicNote reports whether id is a type-1 publish link that exists
// but is past expires_time (and not suspended). Used by the web UI to show an
// "expired" page instead of a generic 404; the unauthenticated API still
// returns not-found via PublicNoteShare.
func (s *Shares) IsExpiredPublicNote(ctx context.Context, shareID string) (bool, error) {
	share, err := s.st.Read().ShareByID(ctx, shareID)
	if err != nil {
		return false, err
	}
	if share == nil || share.Type != model.ShareNote || share.Suspended {
		return false, nil
	}
	if share.ExpiresTime <= 0 {
		return false, nil
	}
	return time.Now().UnixMilli() >= share.ExpiresTime, nil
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
	// Unknown email returns a zero-valued ppk (same as a known user without a
	// published key), matching the web anti-enumeration path. Callers must not
	// treat empty fields as "account missing" for probing.
	if u == nil {
		return RecipientPpk{}, nil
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
