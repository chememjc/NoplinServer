package db

import (
	"context"
	"path/filepath"
	"testing"
)

func TestOpenMigrateIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.sqlite")
	d, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	ctx := context.Background()
	if err := d.Migrate(ctx); err != nil {
		t.Fatalf("first migrate: %v", err)
	}
	if err := d.Migrate(ctx); err != nil {
		t.Fatalf("second migrate should be a no-op: %v", err)
	}

	for _, table := range []string{"users", "sessions", "items", "changes", "locks", "schema_migrations"} {
		var n int
		err := d.Reader.QueryRowContext(ctx,
			`SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&n)
		if err != nil || n != 1 {
			t.Errorf("table %s missing (n=%d err=%v)", table, n, err)
		}
	}

	var mode string
	if err := d.Reader.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&mode); err != nil || mode != "wal" {
		t.Errorf("journal_mode = %q err=%v, want wal", mode, err)
	}
}

// TestPending: on a fresh database every migration is pending (without the
// bootstrap table existing); after Migrate none are; forgetting an applied
// version makes exactly that migration pending again.
func TestPending(t *testing.T) {
	d, err := OpenSQLite(filepath.Join(t.TempDir(), "test.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	ctx := context.Background()

	all, err := loadMigrations(d.Dialect.Name())
	if err != nil {
		t.Fatal(err)
	}
	names, err := d.Pending(ctx)
	if err != nil {
		t.Fatalf("Pending on fresh db: %v", err)
	}
	if len(names) != len(all) || len(all) == 0 {
		t.Fatalf("fresh db: %d pending, want all %d", len(names), len(all))
	}

	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if names, err = d.Pending(ctx); err != nil || len(names) != 0 {
		t.Fatalf("after Migrate: pending = %v err=%v, want none", names, err)
	}

	last := all[len(all)-1]
	if _, err := d.Writer.ExecContext(ctx,
		`DELETE FROM schema_migrations WHERE version = ?`, last.version); err != nil {
		t.Fatal(err)
	}
	names, err = d.Pending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(names) != 1 || names[0] != last.name {
		t.Fatalf("pending = %v, want [%s]", names, last.name)
	}
}
