// Package sqldb implements store.Store over database/sql for every backend
// Noplin supports (SQLite, PostgreSQL, MySQL/MariaDB). The SQL is written
// once in canonical form; a dialect.Dialect renders the few backend-specific
// fragments and classifies driver errors.
package sqldb

import (
	"context"
	"database/sql"
	"strings"
	"sync"

	"curtisanalytical.com/noplin/internal/db"
	"curtisanalytical.com/noplin/internal/store"
	"curtisanalytical.com/noplin/internal/store/dialect"
)

// maxWriteRetries bounds WriteTx retries on transient serialization failures.
const maxWriteRetries = 3

// dbtx is the subset of *sql.DB / *sql.Tx the queries need.
type dbtx interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// queries implements store.Q against any dbtx, rebinding canonical SQL to the
// active dialect. A per-store cache makes rebinding free after first use.
type queries struct {
	db      dbtx
	d       dialect.Dialect
	rebound *sync.Map // canonical string -> rebound string
}

var _ store.Q = (*queries)(nil)

func (q *queries) rebind(canonical string) string {
	if v, ok := q.rebound.Load(canonical); ok {
		return v.(string)
	}
	out := canonical
	if strings.Contains(out, emptyBlobSentinel) {
		out = strings.ReplaceAll(out, emptyBlobSentinel, q.d.EmptyBlob())
	}
	out = q.d.Rebind(out)
	q.rebound.Store(canonical, out)
	return out
}

// emptyBlobSentinel is replaced with the dialect's zero-length blob literal.
const emptyBlobSentinel = "%EMPTYBLOB%"

func (q *queries) exec(ctx context.Context, canonical string, args ...any) (sql.Result, error) {
	return q.db.ExecContext(ctx, q.rebind(canonical), args...)
}

func (q *queries) query(ctx context.Context, canonical string, args ...any) (*sql.Rows, error) {
	return q.db.QueryContext(ctx, q.rebind(canonical), args...)
}

func (q *queries) queryRow(ctx context.Context, canonical string, args ...any) *sql.Row {
	return q.db.QueryRowContext(ctx, q.rebind(canonical), args...)
}

type Store struct {
	d       *db.DB
	dialect dialect.Dialect
	rebound *sync.Map
	readQ   *queries
}

var _ store.Store = (*Store)(nil)

func New(d *db.DB) *Store {
	rebound := &sync.Map{}
	return &Store{
		d:       d,
		dialect: d.Dialect,
		rebound: rebound,
		readQ:   &queries{db: d.Reader, d: d.Dialect, rebound: rebound},
	}
}

func (s *Store) Read() store.Q { return s.readQ }

// WriteTx runs fn inside a write transaction, retrying on transient
// serialization/deadlock/busy failures. Because fn may be invoked more than
// once, it must not have side effects outside the store.Q it is given
// (values re-derived from the DB each attempt are fine).
func (s *Store) WriteTx(ctx context.Context, fn func(store.Q) error) error {
	var err error
	for attempt := 0; attempt < maxWriteRetries; attempt++ {
		var tx *sql.Tx
		tx, err = s.d.Writer.BeginTx(ctx, nil)
		if err != nil {
			if s.dialect.IsRetryable(err) && ctx.Err() == nil {
				continue
			}
			return err
		}
		q := &queries{db: tx, d: s.dialect, rebound: s.rebound}
		if err = fn(q); err != nil {
			tx.Rollback()
			if s.dialect.IsRetryable(err) && ctx.Err() == nil {
				continue
			}
			return err
		}
		if err = tx.Commit(); err != nil {
			if s.dialect.IsRetryable(err) && ctx.Err() == nil {
				continue
			}
			return err
		}
		return nil
	}
	return err
}

func (s *Store) Close() error { return s.d.Close() }

// mapErr converts driver-level unique-constraint violations to ErrDuplicate.
func (q *queries) mapErr(err error) error {
	if err == nil {
		return nil
	}
	if q.d.IsUniqueViolation(err) {
		return store.ErrDuplicate
	}
	return err
}
