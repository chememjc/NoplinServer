// Package backup takes consistent SQLite snapshots of the Noplin database
// and prunes old ones according to a retention count.
//
// modernc.org/sqlite is a pure-Go driver with no C backup API, so a
// snapshot is taken with SQLite's own `VACUUM INTO`, which is safe to run
// concurrently with WAL readers and writers on the same database.
package backup

import (
	"compress/gzip"
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Options configures a single backup run.
type Options struct {
	Dir    string // snapshot directory, created with 0700 if missing
	Retain int    // number of snapshots to keep; <= 0 disables pruning
	Gzip   bool   // gzip-compress the snapshot after it is written
}

const (
	namePrefix = "noplin-"
	timeLayout = "20060102-150405"
)

// Run creates a consistent snapshot of the database on conn, optionally
// gzip-compresses it, prunes old snapshots per opts.Retain, and returns the
// final snapshot path.
func Run(ctx context.Context, conn *sql.DB, opts Options) (string, error) {
	var dirModeWarning string
	if err := os.MkdirAll(opts.Dir, 0o700); err != nil {
		return "", fmt.Errorf("backup: create dir %s: %w", opts.Dir, err)
	}
	// MkdirAll does not tighten a directory that already exists, and the
	// documented Docker setup has the operator pre-create ./backups on the
	// host (typically 0755). Try to correct it: a snapshot is a complete copy
	// of the database — every password hash, every wrapped TOTP secret, every
	// note.
	//
	// Best-effort on purpose. Chmod returns EPERM when the process does not
	// OWN the directory, which is the normal case for a bind-mounted host
	// directory; failing the run there would break every backup in the
	// documented Docker layout. The snapshot file itself is chmod'ed below and
	// that one must succeed, since we create it.
	if err := os.Chmod(opts.Dir, 0o700); err != nil {
		dirModeWarning = fmt.Sprintf("could not tighten backup dir %s to 0700 (%v); "+
			"ensure it is not readable by other local accounts", opts.Dir, err)
	}

	base := namePrefix + time.Now().UTC().Format(timeLayout)
	uniqueBase, err := uniqueBase(opts.Dir, base)
	if err != nil {
		return "", fmt.Errorf("backup: pick snapshot name: %w", err)
	}
	rawPath := filepath.Join(opts.Dir, uniqueBase+".sqlite")

	// VACUUM INTO must run outside any transaction. conn is the raw *sql.DB
	// (never a *sql.Tx), so this Exec is its own implicit statement, not
	// part of an open transaction. The target path is a bound parameter;
	// modernc.org/sqlite supports parameter binding for VACUUM INTO, so no
	// manual quoting/escaping of the path is needed.
	if _, err := conn.ExecContext(ctx, `VACUUM INTO ?`, rawPath); err != nil {
		// A failed or canceled VACUUM INTO can leave a partial output file —
		// real database pages, at SQLite's default 0666&^umask, matching the
		// snapshot naming (so it would even consume a retention slot). Remove
		// it; it must never linger.
		os.Remove(rawPath)
		return "", fmt.Errorf("backup: vacuum into %s: %w", rawPath, err)
	}
	// SQLite creates this file itself, at 0666 &^ umask — so with a default
	// 0022 umask it lands world-readable. Only the gzip output was explicitly
	// locked down, leaving the raw snapshot exposed for the whole compression
	// window, and permanently when backup.gzip is off.
	if err := os.Chmod(rawPath, 0o600); err != nil {
		os.Remove(rawPath)
		return "", fmt.Errorf("backup: tighten snapshot %s: %w", rawPath, err)
	}

	finalPath := rawPath
	if opts.Gzip {
		finalPath, err = gzipFile(rawPath)
		if err != nil {
			return "", err
		}
	}

	if dirModeWarning != "" {
		// Surfaced through the returned path's caller via the log; the backup
		// itself succeeded, so this must not be an error.
		slog.Warn("backup: " + dirModeWarning)
	}

	if opts.Retain > 0 {
		if _, err := Prune(opts.Dir, opts.Retain); err != nil {
			return finalPath, fmt.Errorf("backup: prune: %w", err)
		}
	}

	return finalPath, nil
}

// uniqueBase returns base, or base-N for the smallest N >= 1, such that
// neither <candidate>.sqlite nor <candidate>.sqlite.gz exists in dir. Both
// extensions are checked regardless of opts.Gzip: the raw .sqlite file is
// removed once gzipped, so on a fast schedule a later run picking the same
// timestamp could otherwise reuse a base name whose .sqlite.gz output is
// still on disk, and collide when it gzips its own snapshot.
func uniqueBase(dir, base string) (string, error) {
	candidate := base
	for n := 0; ; n++ {
		if n > 0 {
			candidate = fmt.Sprintf("%s-%d", base, n)
		}
		rawExists, err := fileExists(filepath.Join(dir, candidate+".sqlite"))
		if err != nil {
			return "", err
		}
		gzExists, err := fileExists(filepath.Join(dir, candidate+".sqlite.gz"))
		if err != nil {
			return "", err
		}
		if !rawExists && !gzExists {
			return candidate, nil
		}
	}
}

func fileExists(path string) (bool, error) {
	_, err := os.Stat(path)
	if err == nil {
		return true, nil
	}
	if os.IsNotExist(err) {
		return false, nil
	}
	return false, err
}

// gzipFile compresses rawPath to rawPath+".gz", fsyncs it, and removes the
// raw snapshot. It returns the gzip path.
func gzipFile(rawPath string) (string, error) {
	gzPath := rawPath + ".gz"
	if err := compressFile(rawPath, gzPath); err != nil {
		os.Remove(gzPath)
		return "", err
	}
	if err := os.Remove(rawPath); err != nil {
		return "", fmt.Errorf("backup: remove raw snapshot %s: %w", rawPath, err)
	}
	return gzPath, nil
}

func compressFile(rawPath, gzPath string) error {
	src, err := os.Open(rawPath)
	if err != nil {
		return fmt.Errorf("backup: open snapshot: %w", err)
	}
	defer src.Close()

	dst, err := os.OpenFile(gzPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("backup: create gzip snapshot: %w", err)
	}
	defer dst.Close()

	gw := gzip.NewWriter(dst)
	if _, err := io.Copy(gw, src); err != nil {
		return fmt.Errorf("backup: gzip compress: %w", err)
	}
	if err := gw.Close(); err != nil {
		return fmt.Errorf("backup: gzip close: %w", err)
	}
	if err := dst.Sync(); err != nil {
		return fmt.Errorf("backup: fsync gzip snapshot: %w", err)
	}
	return nil
}

// Prune removes all noplin-*.sqlite / noplin-*.sqlite.gz snapshots in dir
// except the `retain` most recent, keeping the newest by filename (which
// sorts chronologically given the fixed-width timestamp naming scheme).
// Files that don't match the naming pattern are left untouched. It returns
// the full paths removed.
func Prune(dir string, retain int) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("backup: read dir %s: %w", dir, err)
	}
	if retain < 0 {
		retain = 0
	}

	var names []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if isSnapshotName(e.Name()) {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	if len(names) <= retain {
		return nil, nil
	}

	var removed []string
	for _, n := range names[:len(names)-retain] {
		p := filepath.Join(dir, n)
		if err := os.Remove(p); err != nil {
			return removed, fmt.Errorf("backup: remove %s: %w", p, err)
		}
		removed = append(removed, p)
	}
	return removed, nil
}

func isSnapshotName(name string) bool {
	if !strings.HasPrefix(name, namePrefix) {
		return false
	}
	return strings.HasSuffix(name, ".sqlite") || strings.HasSuffix(name, ".sqlite.gz")
}
