package backup

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"curtisanalytical.com/noplin/internal/db"
	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/store"
	"curtisanalytical.com/noplin/internal/store/sqldb"

	_ "modernc.org/sqlite"
)

const sqliteMagic = "SQLite format 3\x00"

func newSourceDB(t *testing.T) (*db.DB, *model.User) {
	t.Helper()
	d, err := db.OpenSQLite(filepath.Join(t.TempDir(), "src.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	if err := d.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}

	st := sqldb.New(d)
	u := &model.User{
		ID: model.NewID(), Email: "backup@example.com", PasswordHash: "x",
		Enabled: true, CreatedTime: 1, UpdatedTime: 1,
	}
	err = st.WriteTx(context.Background(), func(q store.Q) error { return q.CreateUser(context.Background(), u) })
	if err != nil {
		t.Fatal(err)
	}
	return d, u
}

// openAndCountUsers opens path as a plain SQLite connection (not through
// internal/db, to keep this test independent of that package's pragmas) and
// returns the number of rows in the users table.
func openAndCountUsers(t *testing.T, path string) int {
	t.Helper()
	conn, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var n int
	if err := conn.QueryRowContext(context.Background(), `SELECT count(*) FROM users`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestRunProducesOpenableSnapshot(t *testing.T) {
	d, u := newSourceDB(t)
	dir := filepath.Join(t.TempDir(), "backups")

	path, err := Run(context.Background(), d.Writer, Options{Dir: dir, Retain: 5})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if filepath.Dir(path) != dir {
		t.Fatalf("snapshot path %s not in dir %s", path, dir)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("snapshot missing: %v", err)
	}

	if n := openAndCountUsers(t, path); n != 1 {
		t.Fatalf("snapshot has %d users, want 1 (user %s)", n, u.ID)
	}
}

func TestRunGzip(t *testing.T) {
	d, _ := newSourceDB(t)
	dir := filepath.Join(t.TempDir(), "backups")

	path, err := Run(context.Background(), d.Writer, Options{Dir: dir, Retain: 5, Gzip: true})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if filepath.Ext(path) != ".gz" {
		t.Fatalf("expected .gz path, got %s", path)
	}
	if _, err := os.Stat(path[:len(path)-len(".gz")]); !os.IsNotExist(err) {
		t.Fatalf("raw snapshot should have been removed after gzip, stat err = %v", err)
	}

	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatalf("not valid gzip: %v", err)
	}
	defer gr.Close()

	var buf bytes.Buffer
	if _, err := io.Copy(&buf, gr); err != nil {
		t.Fatalf("decompress: %v", err)
	}
	if buf.Len() < len(sqliteMagic) || buf.String()[:len(sqliteMagic)] != sqliteMagic {
		t.Fatalf("decompressed content does not start with SQLite magic bytes")
	}
}

func TestPruneKeepsNewestAndIgnoresUnrelated(t *testing.T) {
	dir := t.TempDir()

	names := []string{
		"noplin-20260101-000000.sqlite",
		"noplin-20260102-000000.sqlite",
		"noplin-20260103-000000.sqlite.gz",
		"noplin-20260104-000000.sqlite",
	}
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	unrelated := []string{"readme.txt", "noplin.sqlite-wal", "other-20260101.sqlite"}
	for _, n := range unrelated {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	removed, err := Prune(dir, 2)
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if len(removed) != 2 {
		t.Fatalf("removed = %v, want 2 files", removed)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	remaining := map[string]bool{}
	for _, e := range entries {
		remaining[e.Name()] = true
	}
	for _, n := range names[2:] { // two newest snapshots
		if !remaining[n] {
			t.Fatalf("expected %s to survive prune, remaining=%v", n, remaining)
		}
	}
	for _, n := range names[:2] { // two oldest snapshots
		if remaining[n] {
			t.Fatalf("expected %s to be pruned, remaining=%v", n, remaining)
		}
	}
	for _, n := range unrelated {
		if !remaining[n] {
			t.Fatalf("unrelated file %s must never be touched by Prune", n)
		}
	}
}

func TestRunWhileAnotherConnectionHoldsDBOpen(t *testing.T) {
	d, _ := newSourceDB(t)
	dir := filepath.Join(t.TempDir(), "backups")

	// A second reader connection stays open (WAL mode) throughout the
	// backup, mimicking the server's live reader pool during a scheduled
	// snapshot.
	rows, err := d.Reader.QueryContext(context.Background(), `SELECT id FROM users`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()

	path, err := Run(context.Background(), d.Writer, Options{Dir: dir, Retain: 5})
	if err != nil {
		t.Fatalf("Run with concurrent reader open: %v", err)
	}
	if n := openAndCountUsers(t, path); n != 1 {
		t.Fatalf("snapshot has %d users, want 1", n)
	}
}

// TestRunRapidGzipSucession guards against a real bug found in manual
// testing: on a fast schedule, several gzip runs can land on the same
// second's timestamp. The raw .sqlite file is removed right after each run
// gzips it, so a naive uniqueness check against only the .sqlite name lets a
// later run reuse a base whose .sqlite.gz is still on disk from an earlier
// run in the same second, and collide when it gzips its own snapshot.
func TestRunRapidGzipSucession(t *testing.T) {
	d, _ := newSourceDB(t)
	dir := filepath.Join(t.TempDir(), "backups")

	seen := map[string]bool{}
	for i := 0; i < 10; i++ {
		path, err := Run(context.Background(), d.Writer, Options{Dir: dir, Retain: 100, Gzip: true})
		if err != nil {
			t.Fatalf("Run %d: %v", i, err)
		}
		if seen[path] {
			t.Fatalf("Run %d produced duplicate path %s", i, path)
		}
		seen[path] = true
	}
}

func TestRunTwiceSameSecondGetsUniqueNames(t *testing.T) {
	d, _ := newSourceDB(t)
	dir := filepath.Join(t.TempDir(), "backups")

	p1, err := Run(context.Background(), d.Writer, Options{Dir: dir, Retain: 5})
	if err != nil {
		t.Fatalf("Run 1: %v", err)
	}
	p2, err := Run(context.Background(), d.Writer, Options{Dir: dir, Retain: 5})
	if err != nil {
		t.Fatalf("Run 2: %v", err)
	}
	if p1 == p2 {
		t.Fatalf("two runs produced the same path %s", p1)
	}
	// Sanity: both still openable.
	for _, p := range []string{p1, p2} {
		if openAndCountUsers(t, p) != 1 {
			t.Fatalf("snapshot %s does not contain expected user row", p)
		}
	}
}

// TestSnapshotPermissions pins that a snapshot is never readable by other
// local accounts. A backup is a complete copy of the database: password
// hashes, wrapped TOTP secrets, live session ids and every note body.
func TestSnapshotPermissions(t *testing.T) {
	// A permissive umask is exactly the condition that made this a bug:
	// SQLite creates the VACUUM INTO target itself at 0666 &^ umask.
	old := syscall.Umask(0)
	defer syscall.Umask(old)

	for _, gzip := range []bool{false, true} {
		name := "raw"
		if gzip {
			name = "gzip"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			// A pre-existing, loosely-permissioned backup dir (what the
			// documented Docker setup produces) must be tightened too.
			backupDir := filepath.Join(dir, "backups")
			if err := os.MkdirAll(backupDir, 0o755); err != nil {
				t.Fatal(err)
			}
			src, _ := newSourceDB(t)
			path, err := Run(context.Background(), src.Reader, Options{Dir: backupDir, Gzip: gzip})
			if err != nil {
				t.Fatal(err)
			}
			fi, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if perm := fi.Mode().Perm(); perm != 0o600 {
				t.Errorf("snapshot %s mode = %04o, want 0600", filepath.Base(path), perm)
			}
			di, err := os.Stat(backupDir)
			if err != nil {
				t.Fatal(err)
			}
			if perm := di.Mode().Perm(); perm != 0o700 {
				t.Errorf("backup dir mode = %04o, want 0700", perm)
			}
		})
	}
}
