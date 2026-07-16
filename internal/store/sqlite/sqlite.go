// Package sqlite implements store.Store on SQLite.
package sqlite

import (
	"context"
	"database/sql"
	"strings"

	"curtisanalytical.com/noplin/internal/db"
	"curtisanalytical.com/noplin/internal/store"
)

// dbtx is the subset of *sql.DB / *sql.Tx the queries need.
type dbtx interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// queries implements store.Q against any dbtx.
type queries struct {
	db dbtx
}

var _ store.Q = (*queries)(nil)

type Store struct {
	d     *db.DB
	readQ *queries
}

var _ store.Store = (*Store)(nil)

func New(d *db.DB) *Store {
	return &Store{d: d, readQ: &queries{db: d.Reader}}
}

func (s *Store) Read() store.Q { return s.readQ }

func (s *Store) WriteTx(ctx context.Context, fn func(store.Q) error) error {
	// The writer pool is opened with _txlock=immediate, so this transaction
	// takes SQLite's write lock at BEGIN, serializing writers up front.
	tx, err := s.d.Writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(&queries{db: tx}); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (s *Store) Close() error { return s.d.Close() }

// mapErr converts driver-level constraint violations to store errors.
func mapErr(err error) error {
	if err == nil {
		return nil
	}
	if strings.Contains(err.Error(), "UNIQUE constraint failed") {
		return store.ErrDuplicate
	}
	return err
}
