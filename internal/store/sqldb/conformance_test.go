package sqldb

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"

	"curtisanalytical.com/noplin/internal/config"
	"curtisanalytical.com/noplin/internal/db"
	"curtisanalytical.com/noplin/internal/store"
	"curtisanalytical.com/noplin/internal/store/storetest"
)

// TestSQLiteConformance runs the full store.Store conformance suite against
// a fresh temp-file SQLite database. It always runs.
func TestSQLiteConformance(t *testing.T) {
	storetest.RunConformance(t, newSQLiteStore)
}

func newSQLiteStore(t *testing.T) store.Store {
	t.Helper()
	d, err := db.OpenSQLite(filepath.Join(t.TempDir(), "test.sqlite"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := d.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate sqlite: %v", err)
	}
	s := New(d)
	t.Cleanup(func() { s.Close() })
	return s
}

// TestPostgresConformance runs the full store.Store conformance suite
// against a real PostgreSQL server, plus a WriteTx retry test. It requires
// NOPLIN_TEST_POSTGRES_DSN (e.g.
// "postgres://noplin:noplin@localhost:5432/noplin_test?sslmode=disable")
// and skips otherwise. `make test-pg` sets this up against a throwaway
// docker container.
func TestPostgresConformance(t *testing.T) {
	dsn := os.Getenv("NOPLIN_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("NOPLIN_TEST_POSTGRES_DSN not set; skipping PostgreSQL conformance (see `make test-pg`)")
	}
	storetest.RunConformance(t, func(t *testing.T) store.Store {
		return newPostgresStore(t, dsn)
	})
	t.Run("WriteTxRetriesOnTransientError", func(t *testing.T) {
		testWriteTxRetries(t, newPostgresStore(t, dsn), &pgconn.PgError{Code: "40001", Message: "serialization_failure (injected)"})
	})
}

func newPostgresStore(t *testing.T, dsn string) store.Store {
	t.Helper()
	cfg := config.Config{DB: config.DBConfig{Driver: "postgres", DSN: dsn, MaxConns: 5}}
	d, err := db.Open(cfg)
	if err != nil {
		t.Fatalf("open postgres: %v", err)
	}
	// Drop any leftover tables from a prior run so reruns are idempotent,
	// then migrate a fresh schema.
	dropTables(t, d, `DROP TABLE IF EXISTS audit_log, setting_blobs, settings, password_reset_tokens, recovery_codes, share_edit_backups, share_users, shares, user_items, key_values, changes, items, sessions, locks, users, schema_migrations CASCADE`)
	if err := d.Migrate(context.Background()); err != nil {
		d.Close()
		t.Fatalf("migrate postgres: %v", err)
	}
	s := New(d)
	t.Cleanup(func() {
		dropTables(t, d, `DROP TABLE IF EXISTS audit_log, setting_blobs, settings, password_reset_tokens, recovery_codes, share_edit_backups, share_users, shares, user_items, key_values, changes, items, sessions, locks, users, schema_migrations CASCADE`)
		s.Close()
	})
	return s
}

// TestMySQLConformance runs the full store.Store conformance suite against a
// real MySQL/MariaDB server, plus a WriteTx retry test. It requires
// NOPLIN_TEST_MYSQL_DSN (e.g.
// "noplin:noplin@tcp(127.0.0.1:3306)/noplin_test?parseTime=false&collation=utf8mb4_bin")
// and skips otherwise. `make test-mysql` sets this up against a throwaway
// docker container.
func TestMySQLConformance(t *testing.T) {
	dsn := os.Getenv("NOPLIN_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("NOPLIN_TEST_MYSQL_DSN not set; skipping MySQL conformance (see `make test-mysql`)")
	}
	storetest.RunConformance(t, func(t *testing.T) store.Store {
		return newMySQLStore(t, dsn)
	})
	t.Run("WriteTxRetriesOnTransientError", func(t *testing.T) {
		testWriteTxRetries(t, newMySQLStore(t, dsn), &mysql.MySQLError{Number: 1213, Message: "deadlock (injected)"})
	})
}

func newMySQLStore(t *testing.T, dsn string) store.Store {
	t.Helper()
	cfg := config.Config{DB: config.DBConfig{Driver: "mysql", DSN: dsn, MaxConns: 5}}
	d, err := db.Open(cfg)
	if err != nil {
		t.Fatalf("open mysql: %v", err)
	}
	dropMySQLTables(t, d)
	if err := d.Migrate(context.Background()); err != nil {
		d.Close()
		t.Fatalf("migrate mysql: %v", err)
	}
	s := New(d)
	t.Cleanup(func() {
		dropMySQLTables(t, d)
		s.Close()
	})
	return s
}

// dropMySQLTables drops all Noplin tables with foreign-key checks disabled,
// since MySQL rejects dropping a referenced parent table otherwise.
func dropMySQLTables(t *testing.T, d *db.DB) {
	t.Helper()
	ctx := context.Background()
	for _, stmt := range []string{
		`SET FOREIGN_KEY_CHECKS=0`,
		`DROP TABLE IF EXISTS audit_log, setting_blobs, settings, password_reset_tokens, recovery_codes, share_edit_backups, share_users, shares, user_items, key_values, changes, items, sessions, locks, users, schema_migrations`,
		`SET FOREIGN_KEY_CHECKS=1`,
	} {
		if _, err := d.Writer.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("drop mysql tables: %v", err)
		}
	}
}

func dropTables(t *testing.T, d *db.DB, stmt string) {
	t.Helper()
	if _, err := d.Writer.ExecContext(context.Background(), stmt); err != nil {
		t.Fatalf("drop tables: %v", err)
	}
}

// testWriteTxRetries exercises Store.WriteTx's retry loop against a real
// PostgreSQL/MySQL-backed store by having fn return a classified transient
// error (the same error type/code the driver would surface from a real
// serialization failure or deadlock) on the first two attempts and succeed
// on the third, then checks that exceeding the retry budget surfaces an
// error. This is deterministic and avoids relying on a real concurrent
// deadlock, which is inherently racy to reproduce in a test.
func testWriteTxRetries(t *testing.T, s store.Store, transient error) {
	t.Helper()
	ctx := context.Background()

	attempts := 0
	err := s.WriteTx(ctx, func(q store.Q) error {
		attempts++
		if attempts < 3 {
			return transient
		}
		return nil
	})
	if err != nil {
		t.Fatalf("WriteTx should have retried past transient errors and succeeded, got %v (attempts=%d)", err, attempts)
	}
	if attempts != 3 {
		t.Fatalf("attempts = %d, want 3 (2 failures + 1 success)", attempts)
	}

	attempts = 0
	err = s.WriteTx(ctx, func(q store.Q) error {
		attempts++
		return transient
	})
	if err == nil {
		t.Fatal("WriteTx should give up and return an error once the retry budget is exhausted")
	}
	if attempts != 3 {
		t.Fatalf("attempts = %d, want 3 (maxWriteRetries)", attempts)
	}
}
