// Package db opens the Noplin database and applies migrations, for any of
// the backends Noplin supports (SQLite, PostgreSQL, MySQL/MariaDB).
//
// SQLite uses two connection pools: a single-connection writer pool (opened
// with _txlock=immediate so write transactions take the write lock up
// front) and a multi-connection reader pool. Under WAL mode readers never
// block the writer and vice versa. PostgreSQL and MySQL are true
// multi-writer servers, so a single pool serves both roles there.
package db

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"

	"github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib" // driver name "pgx"
	_ "modernc.org/sqlite"

	"curtisanalytical.com/noplin/internal/config"
	"curtisanalytical.com/noplin/internal/store/dialect"
)

type DB struct {
	Writer  *sql.DB
	Reader  *sql.DB
	Path    string // SQLite database file path (empty for external backends)
	Dialect dialect.Dialect
}

func pragmas() string {
	v := url.Values{}
	for _, p := range []string{
		"busy_timeout(5000)",
		"journal_mode(WAL)",
		"foreign_keys(1)",
		"synchronous(NORMAL)",
	} {
		v.Add("_pragma", p)
	}
	return v.Encode()
}

// Open opens the database configured by cfg.DB (driver "sqlite" by default),
// using cfg.DBPath() for the SQLite file location.
func Open(cfg config.Config) (*DB, error) {
	switch cfg.DB.Driver {
	case "", "sqlite":
		return OpenSQLite(cfg.DBPath())
	case "postgres":
		return openPostgres(cfg.DB)
	case "mysql":
		return openMySQL(cfg.DB)
	default:
		return nil, fmt.Errorf("db: unknown driver %q", cfg.DB.Driver)
	}
}

// OpenSQLite creates/opens the SQLite database file at path and returns the
// writer/reader pool pair. It is also used directly by tests that don't need
// a full config.Config.
func OpenSQLite(path string) (*DB, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}

	writer, err := sql.Open("sqlite", "file:"+path+"?"+pragmas()+"&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	writer.SetMaxOpenConns(1)

	reader, err := sql.Open("sqlite", "file:"+path+"?"+pragmas())
	if err != nil {
		writer.Close()
		return nil, err
	}
	reader.SetMaxOpenConns(8)

	d := &DB{Writer: writer, Reader: reader, Path: path, Dialect: dialect.SQLite{}}
	if err := d.ping(); err != nil {
		d.Close()
		return nil, err
	}
	// Defense in depth: the DB holds password hashes and note content, so keep
	// it owner-only regardless of the process umask (systemd sets 0077, but a
	// manual run might not).
	if err := os.Chmod(path, 0o600); err != nil && !os.IsNotExist(err) {
		d.Close()
		return nil, fmt.Errorf("chmod %s: %w", path, err)
	}
	return d, nil
}

// openPostgres opens a single pool (shared by Writer and Reader) against a
// PostgreSQL server via pgx. A password configured via db.password /
// db.password_file is injected into the DSN first (see resolvePostgresDSN).
func openPostgres(cfg config.DBConfig) (*DB, error) {
	dsn, err := resolvePostgresDSN(cfg)
	if err != nil {
		return nil, err
	}
	pool, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, err
	}
	pool.SetMaxOpenConns(cfg.MaxConns)

	d := &DB{Writer: pool, Reader: pool, Dialect: dialect.Postgres{}}
	if err := d.ping(); err != nil {
		d.Close()
		return nil, err
	}
	return d, nil
}

// openMySQL opens a single pool (shared by Writer and Reader) against a
// MySQL/MariaDB server. The DSN must select parseTime=false (Noplin scans
// all timestamps as int64 unix-ms, not time.Time) and a case-sensitive,
// binary collation (collation=utf8mb4_bin), since a case-insensitive
// collation would silently change equality semantics for ids and content
// hashes stored as text. DSN parsing/validation and password injection live
// in mysqlConfig; the pool is opened from the parsed config via NewConnector
// so the password is never re-serialized into a DSN string.
func openMySQL(cfg config.DBConfig) (*DB, error) {
	dc, err := mysqlConfig(cfg)
	if err != nil {
		return nil, err
	}
	connector, err := mysql.NewConnector(dc)
	if err != nil {
		return nil, fmt.Errorf("db: mysql connector: %w", err)
	}
	pool := sql.OpenDB(connector)
	pool.SetMaxOpenConns(cfg.MaxConns)

	d := &DB{Writer: pool, Reader: pool, Dialect: dialect.MySQL{}}
	if err := d.ping(); err != nil {
		d.Close()
		return nil, err
	}
	return d, nil
}

func (d *DB) ping() error {
	seen := map[*sql.DB]bool{}
	for _, p := range []*sql.DB{d.Writer, d.Reader} {
		if seen[p] {
			continue
		}
		seen[p] = true
		if err := p.PingContext(context.Background()); err != nil {
			return fmt.Errorf("open %s: %w", d.Path, err)
		}
	}
	return nil
}

func (d *DB) Close() error {
	if d.Reader == d.Writer {
		return d.Writer.Close()
	}
	rerr := d.Reader.Close()
	werr := d.Writer.Close()
	if werr != nil {
		return werr
	}
	return rerr
}
