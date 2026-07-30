// Package model defines the core data types and enums shared across Noplin
// Server. All timestamps are unix milliseconds unless noted otherwise.
package model

import (
	"crypto/rand"
	"encoding/hex"
	"regexp"
)

// ChangeType is the change-log row type. The numeric values are part of the
// sync wire protocol (delta responses) and must not change.
type ChangeType int

const (
	ChangeCreate ChangeType = 1
	ChangeUpdate ChangeType = 2
	ChangeDelete ChangeType = 3
)

// LockType is the sync lock kind. Values are part of the wire protocol.
type LockType int

const (
	LockSync      LockType = 1
	LockExclusive LockType = 2
)

// ClientType identifies the kind of Joplin client holding a lock. Values are
// part of the wire protocol.
type ClientType int

const (
	ClientDesktop ClientType = 1
	ClientMobile  ClientType = 2
	ClientCLI     ClientType = 3
)

// Joplin item types (the `type_` prop of serialized items). Values mirror
// the client's ModelType enum and are stored in items.jop_type.
const (
	JopNote      = 1
	JopFolder    = 2
	JopSetting   = 3
	JopResource  = 4
	JopTag       = 5
	JopNoteTag   = 6
	JopMasterKey = 9
	JopRevision  = 13
)

// SessionKind distinguishes API sync sessions from browser sessions.
type SessionKind int

const (
	SessionAPI SessionKind = 1
	SessionWeb SessionKind = 2
)

type User struct {
	ID           string
	Email        string
	PasswordHash string
	FullName     string
	IsAdmin      bool
	Enabled      bool
	MaxItemSize  int64 // bytes; 0 = unlimited
	// MaxTotalSize caps the user's total stored bytes (owner-charged); 0 =
	// unlimited. TotalSize is the running sum of the user's owned items'
	// content_size, maintained in the item write path.
	MaxTotalSize int64
	TotalSize    int64
	// TOTPSecret is the AES-GCM encrypted (base64 nonce+ciphertext) TOTP
	// secret; "" means no secret. The raw secret is never persisted.
	TOTPSecret string
	// TOTPEnabled is set once the user confirms a code during enrollment.
	TOTPEnabled bool
	// TOTPRequired lets an admin force this user to enroll in 2FA.
	TOTPRequired bool
	// MustChangePassword forces a password change at the next web login and
	// blocks sync-API logins until cleared. Set when an admin issues a
	// temporary password.
	MustChangePassword bool
	// MaxNoteWidth is the user's preferred note text width in px
	// (0 = use the system default; honored only while the admin allows
	// per-user overrides).
	MaxNoteWidth int64
	CreatedTime  int64
	UpdatedTime  int64
}

// RecoveryCode is a one-time 2FA recovery code. CodeHash is a bcrypt hash of
// the plaintext code shown to the user once at enrollment.
type RecoveryCode struct {
	ID          string
	UserID      string
	CodeHash    string
	Used        bool
	CreatedTime int64
}

// PasswordResetToken is a single-use, expiring password-reset grant.
// TokenHash is the SHA-256 (hex) of the high-entropy token mailed to the user.
type PasswordResetToken struct {
	ID          string
	UserID      string
	TokenHash   string
	Used        bool
	ExpiresTime int64
	CreatedTime int64
}

type Session struct {
	ID          string
	UserID      string
	Kind        SessionKind
	CSRFToken   string // only set for web sessions
	CreatedTime int64
	UpdatedTime int64
}

// Item is one stored sync object. Content holds the exact bytes the client
// uploaded; the Jop* fields are extracted from the serialized props tail of
// Joplin items (names like "<32 hex>.md") and are zero for raw blobs such as
// ".resource/<id>" or "info.json".
type Item struct {
	ID                   string
	UserID               string
	Name                 string
	Content              []byte
	ContentSize          int64
	JopID                string
	JopParentID          string
	JopShareID           string
	JopType              int
	JopEncryptionApplied bool
	JopUpdatedTime       int64
	CreatedTime          int64
	UpdatedTime          int64
}

// Change is one change-log row. Counter provides total ordering; ID is the
// opaque value used as the delta cursor. Under the fan-out model UserID is the
// audience user (not necessarily the item owner): a single item mutation
// records one Change per member of the item's share.
type Change struct {
	Counter         int64
	ID              string
	UserID          string
	ItemID          string
	ItemName        string
	Type            ChangeType
	PreviousShareID string // share id the item carried before this change ("" if none)
	CreatedTime     int64
}

// ShareType distinguishes a public note link from a collaborative folder share.
// Values match Joplin's ShareType (App=2 is historical and unused).
type ShareType int

const (
	ShareNote   ShareType = 1
	ShareFolder ShareType = 3
	// ShareNoteUser is a Noplin extension: a single note shared with specific
	// users, visible in the web UI only. The value is deliberately far outside
	// Joplin's ShareType range and must NEVER appear on the sync wire — every
	// /api/shares* surface filters these rows out, and they carry no
	// user_items grants, no item share_id stamps, and no change rows.
	ShareNoteUser ShareType = 100
)

// ShareUserStatus is a recipient's response to a folder-share invitation.
type ShareUserStatus int

const (
	ShareWaiting  ShareUserStatus = 0
	ShareAccepted ShareUserStatus = 1
	ShareRejected ShareUserStatus = 2
)

// UserItem grants a user access to an item. A user "has" an item iff a
// UserItem row exists; sharing inserts these rows, unsharing removes them.
type UserItem struct {
	ID          int64
	UserID      string
	ItemID      string
	CreatedTime int64
	UpdatedTime int64
}

// Share is a note-publish link (type 1) or a collaborative folder share
// (type 3). ItemID is the server id of the root item; FolderID/NoteID are the
// Joplin ids used on the wire.
type Share struct {
	ID          string
	OwnerID     string
	ItemID      string
	Type        ShareType
	FolderID    string
	NoteID      string
	MasterKeyID string
	Recursive   bool
	// Publishing extensions (type 1). Password is a bcrypt hash ("" = none);
	// ExpiresTime is a unix-ms expiry (0 = never).
	PasswordHash string
	ExpiresTime  int64
	// PasswordPlain stores the publish-link password recoverably so the
	// link's owner can reveal it later ("" = none, or set before this feature
	// existed). Display-only: PasswordHash remains the verification
	// credential and the unlock-cookie HMAC input.
	PasswordPlain string
	// AllowRecipientPublish (type 3) lets accepted folder-share recipients
	// publish notes inside the share.
	AllowRecipientPublish bool
	// AllowAnonymousEdit (type 1) lets anyone holding the link edit the note
	// body through the public page.
	AllowAnonymousEdit bool
	// Suspended pauses the share without tearing it down: recipients and
	// public visitors are denied as if the share did not exist, but every
	// setting and invitation survives for a later resume. Enforced at read
	// time in the access-resolution paths.
	Suspended   bool
	CreatedTime int64
	UpdatedTime int64
}

// ShareEditBackup is the per-publish-share undo slot for anonymous edits: the
// last owner-authored note content, snapshotted before an anonymous edit
// overwrote it. SourceUpdatedTime is the items.updated_time produced by the
// LAST anonymous edit; an intervening owner/client write (any other
// updated_time) triggers a fresh snapshot before the next anonymous edit.
type ShareEditBackup struct {
	ShareID           string
	Body              []byte
	SourceUpdatedTime int64
	CreatedTime       int64
}

// ShareUser is a recipient's membership in a folder share. MasterKey is the
// E2EE folder key sealed to the recipient's public key (server never reads it).
// CanWrite is a Noplin extension enforced server-side (read-only shares).
type ShareUser struct {
	ID          string
	ShareID     string
	UserID      string
	Status      ShareUserStatus
	MasterKey   string
	CanWrite    bool
	CreatedTime int64
	UpdatedTime int64
}

// NoteShareGrant pairs a note-user share (type 100) with the recipient's
// write capability, for listing the notes shared with a viewer.
type NoteShareGrant struct {
	Share    Share
	CanWrite bool
}

// AuditEntry is one append-only audit-log row. ID is an autoincrement cursor
// (0 before insert). ActorUserID/ActorEmail identify who acted (empty for
// anonymous/failed logins); Action is a stable machine name (e.g.
// "login.success"); Target/Detail are free-form context; IP is the resolved
// client address.
type AuditEntry struct {
	ID          int64
	ActorUserID string
	ActorEmail  string
	Action      string
	Target      string
	Detail      string
	IP          string
	CreatedTime int64
}

// SettingBlob is a binary settings value (an admin-uploaded branding asset
// such as a logo or favicon) stored outside the text-only settings table.
// Key is the settings-style dotted name (e.g. "branding.logo"); Mime is the
// asset's Content-Type, stored alongside the bytes so it can be served
// without re-sniffing.
type SettingBlob struct {
	Key         string
	Mime        string
	Content     []byte
	UpdatedTime int64
}

type Lock struct {
	ID          string
	UserID      string
	Type        LockType
	ClientType  ClientType
	ClientID    string
	UpdatedTime int64
}

// NewID returns a random 32-character lowercase hex id, the same shape as
// Joplin item ids.
func NewID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err) // crypto/rand failure is not recoverable
	}
	return hex.EncodeToString(b[:])
}

var itemNameRe = regexp.MustCompile(`^[0-9a-zA-Z]{32}\.md$`)

// IsJoplinItemName reports whether name is a serialized Joplin item
// ("<32 hex>.md") whose props tail must be parsed on upload.
func IsJoplinItemName(name string) bool {
	return itemNameRe.MatchString(name)
}
