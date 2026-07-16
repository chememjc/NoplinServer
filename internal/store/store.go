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

// Q is the query set available both on the read pool and inside a write
// transaction. Lookup methods return (nil, nil) when no row matches.
type Q interface {
	// Users
	CreateUser(ctx context.Context, u *model.User) error
	UserByEmail(ctx context.Context, email string) (*model.User, error)
	UserByID(ctx context.Context, id string) (*model.User, error)
	UpdateUser(ctx context.Context, u *model.User) error
	ListUsers(ctx context.Context) ([]model.User, error)

	// Sessions
	CreateSession(ctx context.Context, s *model.Session) error
	SessionByID(ctx context.Context, id string) (*model.Session, error)
	DeleteSession(ctx context.Context, id string) error
	DeleteSessionsBefore(ctx context.Context, cutoff int64) (int64, error)

	// Items. "Meta" variants omit the content blob.
	ItemByName(ctx context.Context, userID, name string) (*model.Item, error)
	ItemMetaByName(ctx context.Context, userID, name string) (*model.Item, error)
	CreateItem(ctx context.Context, it *model.Item) error
	UpdateItem(ctx context.Context, it *model.Item) error
	DeleteItem(ctx context.Context, userID, name string) error
	ItemMetasByPrefix(ctx context.Context, userID, prefix string, limit, offset int) ([]model.Item, error)
	ItemMetasByJopType(ctx context.Context, userID string, jopType int) ([]model.Item, error)
	ItemByJopID(ctx context.Context, userID, jopID string) (*model.Item, error)
	ListItemMetas(ctx context.Context, userID string) ([]model.Item, error)

	// Changes
	InsertChange(ctx context.Context, ch *model.Change) error
	ChangeByID(ctx context.Context, id string) (*model.Change, error)
	ChangesAfter(ctx context.Context, userID string, afterCounter int64, limit int) ([]model.Change, error)
	PruneSupersededChanges(ctx context.Context, before int64) (int64, error)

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
