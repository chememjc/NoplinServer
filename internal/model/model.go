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
	CreatedTime  int64
	UpdatedTime  int64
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
// opaque value used as the delta cursor.
type Change struct {
	Counter     int64
	ID          string
	UserID      string
	ItemID      string
	ItemName    string
	Type        ChangeType
	CreatedTime int64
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
