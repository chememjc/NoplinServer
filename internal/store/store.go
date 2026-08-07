// Package store defines the persistence interface for Noplin Server.
//
// The SQLite implementation lives in store/sqlite. Additional backends
// (MySQL/MariaDB, PostgreSQL) implement the same interfaces later.
package store

import (
	"context"
	"errors"

	"curtisanalytical.com/noplin/internal/model"
)

// ErrDuplicate is returned when a uniqueness constraint is violated
// (e.g. creating an item name or user email that already exists).
var ErrDuplicate = errors.New("store: duplicate")

// AuditFilter narrows an AuditPage query. Zero-valued fields impose no
// constraint. BeforeID is a keyset cursor: only rows with id < BeforeID are
// returned (0 = from the newest). Limit caps the page size.
type AuditFilter struct {
	Actor    string // matches actor_user_id OR actor_email
	Action   string // exact action match
	BeforeID int64
	Limit    int
}

// Q is the query set available both on the read pool and inside a write
// transaction. Lookup methods return (nil, nil) when no row matches.
type Q interface {
	// Users
	CreateUser(ctx context.Context, u *model.User) error
	UserByEmail(ctx context.Context, email string) (*model.User, error)
	UserByID(ctx context.Context, id string) (*model.User, error)
	UpdateUser(ctx context.Context, u *model.User) error
	ListUsers(ctx context.Context) ([]model.User, error)
	// AddUserTotalSize atomically adjusts a user's maintained total_size by
	// delta (bytes; may be negative). Kept in the same tx as the item write so
	// the owner-charged quota running total stays consistent.
	AddUserTotalSize(ctx context.Context, userID string, delta int64) error
	// ChargeUserTotalSize adds a positive delta only if the result stays
	// within limit (0 = unlimited), reporting whether it applied. The check
	// and the increment are one statement so the database enforces the quota:
	// a read-then-write in Go is only serialized by SQLite's single writer and
	// is racy on Postgres and MySQL, where N concurrent uploads all observe
	// the same pre-increment total and all pass.
	ChargeUserTotalSize(ctx context.Context, userID string, delta, limit int64) (bool, error)
	// ConsumeTOTPStep records step as used for userID, reporting false if a
	// step at least that recent was already consumed. This is the one-time-use
	// check for TOTP codes (RFC 6238 section 5.2) and must be a
	// compare-and-set: a read-then-write would let two concurrent submissions
	// of the same captured code both observe the old value and both succeed.
	ConsumeTOTPStep(ctx context.Context, userID string, step int64) (bool, error)

	// Two-factor recovery codes (bcrypt-hashed, one-time).
	CreateRecoveryCodes(ctx context.Context, codes []model.RecoveryCode) error
	RecoveryCodesByUser(ctx context.Context, userID string) ([]model.RecoveryCode, error)
	MarkRecoveryCodeUsed(ctx context.Context, id string) error
	DeleteRecoveryCodesByUser(ctx context.Context, userID string) error

	// Password-reset tokens (single-use, expiring).
	CreatePasswordResetToken(ctx context.Context, t *model.PasswordResetToken) error
	PasswordResetTokenByHash(ctx context.Context, hash string) (*model.PasswordResetToken, error)
	MarkPasswordResetTokenUsed(ctx context.Context, id string) error
	DeletePasswordResetTokensByUser(ctx context.Context, userID string) error

	// Sessions
	CreateSession(ctx context.Context, s *model.Session) error
	SessionByID(ctx context.Context, id string) (*model.Session, error)
	// SessionsByUser lists non-expired sessions for the user (created_time >= cutoff), newest first.
	SessionsByUser(ctx context.Context, userID string, cutoff int64) ([]model.Session, error)
	DeleteSession(ctx context.Context, id string) error
	DeleteSessionsByUser(ctx context.Context, userID string) error
	DeleteSessionsBefore(ctx context.Context, cutoff int64) (int64, error)
	CountActiveSessions(ctx context.Context, cutoff int64) (int64, error)

	// Items. Reads are access-scoped through user_items (owner or shared);
	// "Meta" variants omit the content blob. The *ByID / *ByShareID reads are
	// NOT access-scoped and are for the reconciler / share machinery only.
	ItemByName(ctx context.Context, userID, name string) (*model.Item, error)
	ItemMetaByName(ctx context.Context, userID, name string) (*model.Item, error)
	ItemMetaByNameLocked(ctx context.Context, userID, name string) (*model.Item, error)
	ItemMetaByID(ctx context.Context, id string) (*model.Item, error)
	// ItemByID fetches an item with content by server id, NOT access-scoped.
	// For the publish serve paths, which key off the share's stored ItemID.
	ItemByID(ctx context.Context, id string) (*model.Item, error)
	CreateItem(ctx context.Context, it *model.Item) error
	UpdateItem(ctx context.Context, it *model.Item) error
	DeleteItemByID(ctx context.Context, id string) error
	ItemMetasByPrefix(ctx context.Context, userID, prefix string, limit, offset int) ([]model.Item, error)
	ItemMetasByJopType(ctx context.Context, userID string, jopType int) ([]model.Item, error)
	// ItemMetasByJopParent returns the metas of items whose jop_parent_id equals
	// parentJopID, access-scoped through user_items, ordered by name. Backs the
	// folder-subtree walk used by scoped JEX export.
	ItemMetasByJopParent(ctx context.Context, userID, parentJopID string) ([]model.Item, error)
	ItemByJopID(ctx context.Context, userID, jopID string) (*model.Item, error)
	ListItemMetas(ctx context.Context, userID string) ([]model.Item, error)
	ItemMetasByShareID(ctx context.Context, shareID string) ([]model.Item, error)
	// ItemContentByOwnerName returns the content blob of the item named `name`
	// owned by ownerID, with no access scoping. Used to read a user's own
	// info.json (their published public key). Returns (nil, nil) if absent.
	ItemContentByOwnerName(ctx context.Context, ownerID, name string) ([]byte, error)

	// User-items (the access-grant fan-out table).
	CreateUserItem(ctx context.Context, userID, itemID string, now int64) (created bool, err error)
	DeleteUserItem(ctx context.Context, userID, itemID string) (deleted bool, err error)
	UserItemExists(ctx context.Context, userID, itemID string) (bool, error)
	UserIDsByItem(ctx context.Context, itemID string) ([]string, error)
	DeleteUserItemsByItem(ctx context.Context, itemID string) error
	ItemMetasByShareAndUser(ctx context.Context, shareID, userID string) ([]model.Item, error)

	// Shares
	CreateShare(ctx context.Context, s *model.Share) error
	UpdateShare(ctx context.Context, s *model.Share) error
	ShareByID(ctx context.Context, id string) (*model.Share, error)
	ShareByItem(ctx context.Context, ownerID, itemID string) (*model.Share, error)
	ShareByFolder(ctx context.Context, ownerID, folderJopID string) (*model.Share, error)
	ShareByNote(ctx context.Context, ownerID, noteJopID string) (*model.Share, error)
	SharesByOwner(ctx context.Context, ownerID string) ([]model.Share, error)
	// AllShares enumerates every share across all owners, for the reconciler's
	// periodic missing-user_items repair pass.
	AllShares(ctx context.Context) ([]model.Share, error)
	DeleteShare(ctx context.Context, id string) error
	// NoteSharesByJopID returns every publish (type 1) share for a note jop
	// id, across owners. Jop ids can collide across accounts, so callers MUST
	// authorization-filter the result by the underlying ItemID.
	NoteSharesByJopID(ctx context.Context, noteJopID string) ([]model.Share, error)
	// SharesByItemID returns every share (any owner) pointing at a server item
	// id, for tearing down publish/note-user links when their item is deleted.
	SharesByItemID(ctx context.Context, itemID string) ([]model.Share, error)
	// Note-user shares (type 100, web-only — see model.ShareNoteUser). The
	// list/count variants join items so grants whose note was deleted confer
	// nothing.
	NoteShareForViewer(ctx context.Context, viewerID, noteJopID string) (*model.Share, *model.ShareUser, error)
	NoteUserSharesForViewer(ctx context.Context, viewerID string) ([]model.NoteShareGrant, error)
	NoteUserSharesByOwner(ctx context.Context, ownerID string) ([]model.Share, error)
	PublishedSharesByOwner(ctx context.Context, ownerID string) ([]model.Share, error)
	CountNoteSharesToViewer(ctx context.Context, viewerID string) (int64, error)
	CountNoteSharesByOwner(ctx context.Context, ownerID string) (int64, error)
	CountPublishedSharesByOwner(ctx context.Context, ownerID string) (int64, error)

	// Share edit backups: per-publish-share undo slot for anonymous edits.
	ShareEditBackupGet(ctx context.Context, shareID string) (*model.ShareEditBackup, error)
	ShareEditBackupUpsert(ctx context.Context, b *model.ShareEditBackup) error
	ShareEditBackupDelete(ctx context.Context, shareID string) error

	// Share-users
	CreateShareUser(ctx context.Context, su *model.ShareUser) error
	UpdateShareUser(ctx context.Context, su *model.ShareUser) error
	ShareUserByID(ctx context.Context, id string) (*model.ShareUser, error)
	ShareUserByShareAndUser(ctx context.Context, shareID, userID string) (*model.ShareUser, error)
	ShareUsersByShare(ctx context.Context, shareID string) ([]model.ShareUser, error)
	ShareUsersByUser(ctx context.Context, userID string) ([]model.ShareUser, error)
	DeleteShareUser(ctx context.Context, id string) error
	AcceptedShareUserIDs(ctx context.Context, shareID string) ([]string, error)

	// Changes
	InsertChange(ctx context.Context, ch *model.Change) error
	InsertChanges(ctx context.Context, chs []model.Change) error
	ChangeByID(ctx context.Context, id string) (*model.Change, error)
	ChangesAfter(ctx context.Context, userID string, afterCounter int64, limit int) ([]model.Change, error)
	ChangesAfterGlobal(ctx context.Context, afterCounter int64, limit int) ([]model.Change, error)
	PruneSupersededChanges(ctx context.Context, before int64) (int64, error)

	// Key-values (reconciler cursor, misc server state).
	KVGet(ctx context.Context, key string) (value string, ok bool, err error)
	KVSet(ctx context.Context, key, value string, now int64) error

	// Settings (DB-backed runtime overrides for feature flags/quota defaults).
	SettingGet(ctx context.Context, key string) (value string, ok bool, err error)
	SettingAll(ctx context.Context) (map[string]string, error)
	SettingSet(ctx context.Context, key, value string, now int64) error
	SettingDelete(ctx context.Context, key string) error

	// Setting blobs (binary settings values, e.g. admin-uploaded branding
	// assets, stored outside the text-only settings table). SettingBlobGet
	// returns (nil, nil) when key is absent, matching the other lookup methods.
	// SettingBlobList returns metadata only — Key, Mime and UpdatedTime, with
	// Content left nil — for every blob whose key starts with prefix, ordered
	// by key ascending; prefix is always an internal constant and contains no
	// SQL LIKE metacharacters (callers must not pass user input).
	SettingBlobGet(ctx context.Context, key string) (*model.SettingBlob, error)
	SettingBlobList(ctx context.Context, prefix string) ([]model.SettingBlob, error)
	SettingBlobSet(ctx context.Context, b *model.SettingBlob) error
	SettingBlobDelete(ctx context.Context, key string) error

	// Audit log (append-only, except for explicit admin trims). AuditPage
	// returns rows newest-first, filtered by the non-empty fields of
	// AuditFilter and paginated by an id cursor. AuditBefore is the trim
	// export cursor: up to limit rows with created_time < cutoff and
	// id > afterID, ordered by id ascending. DeleteAuditBefore removes rows
	// with created_time < cutoff AND id <= maxID and reports how many; the
	// maxID bound (captured at export time) guarantees rows appended during
	// an export are never deleted un-archived.
	AppendAudit(ctx context.Context, e *model.AuditEntry) error
	AuditPage(ctx context.Context, f AuditFilter) ([]model.AuditEntry, error)
	AuditBefore(ctx context.Context, cutoff, afterID int64, limit int) ([]model.AuditEntry, error)
	DeleteAuditBefore(ctx context.Context, cutoff, maxID int64) (int64, error)

	// Locks
	Locks(ctx context.Context, userID string, activeSince int64) ([]model.Lock, error)
	UpsertLock(ctx context.Context, l *model.Lock) error
	DeleteLock(ctx context.Context, userID string, t model.LockType, ct model.ClientType, clientID string) error
	DeleteLocksBefore(ctx context.Context, userID string, cutoff int64) error
}

// Store is the top-level persistence handle.
type Store interface {
	// Read returns queries bound to the read pool. Do not use it for writes.
	Read() Q
	// WriteTx runs fn inside a single write transaction, committing on nil
	// return and rolling back otherwise. All mutations must happen here so
	// that item writes and their change-log rows stay atomic.
	WriteTx(ctx context.Context, fn func(Q) error) error
	Close() error
}
