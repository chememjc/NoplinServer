// Package db opens the Noplin SQLite database and applies migrations.
//
// Two connection pools are used: a single-connection writer pool (opened
// with _txlock=immediate so write transactions take the write lock up
// front) and a multi-connection reader pool. Under WAL mode readers never
// block the writer and vice versa.
package db

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"

	_ "modernc.org/sqlite"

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

// Open creates/opens the database file at path and returns the pool pair.
func Open(path string) (*DB, error) {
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

func (d *DB) ping() error {
	for _, p := range []*sql.DB{d.Writer, d.Reader} {
		if err := p.PingContext(context.Background()); err != nil {
			return fmt.Errorf("open %s: %w", d.Path, err)
		}
	}
	return nil
}

func (d *DB) Close() error {
	rerr := d.Reader.Close()
	werr := d.Writer.Close()
	if werr != nil {
		return werr
	}
	return rerr
}
