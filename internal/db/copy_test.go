package db

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"curtisanalytical.com/noplin/internal/config"
)

// openTestSQLite opens and migrates a fresh temp-file SQLite database.
func openTestSQLite(t *testing.T) *DB {
	t.Helper()
	d, err := OpenSQLite(filepath.Join(t.TempDir(), "test.sqlite"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { d.Close() })
	if err := d.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate sqlite: %v", err)
	}
	return d
}

// openTestEngine opens a migrated, empty database for the given driver.
// sqlite is always available (temp file); postgres/mysql come from the
// NOPLIN_TEST_POSTGRES_DSN / NOPLIN_TEST_MYSQL_DSN throwaway servers that
// `make test-pg` / `make test-mysql` provide, and skip when unset. External
// engines are dropped clean before migrating so reruns are idempotent.
func openTestEngine(t *testing.T, driver string) *DB {
	t.Helper()
	if driver == "sqlite" {
		return openTestSQLite(t)
	}
	envVar := map[string]string{
		"postgres": "NOPLIN_TEST_POSTGRES_DSN",
		"mysql":    "NOPLIN_TEST_MYSQL_DSN",
	}[driver]
	dsn := os.Getenv(envVar)
	if dsn == "" {
		t.Skipf("%s not set; skipping %s copy test (see `make test-pg` / `make test-mysql`)", envVar, driver)
	}
	d, err := Open(config.Config{DB: config.DBConfig{Driver: driver, DSN: dsn, MaxConns: 5}})
	if err != nil {
		t.Fatalf("open %s: %v", driver, err)
	}
	t.Cleanup(func() { d.Close() })
	dropAllTables(t, d)
	t.Cleanup(func() { dropAllTables(t, d) })
	if err := d.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate %s: %v", driver, err)
	}
	return d
}

// dropAllTables removes every Noplin table (including schema_migrations) so
// the next Migrate starts from nothing. MySQL needs FK checks off to drop a
// referenced parent.
func dropAllTables(t *testing.T, d *DB) {
	t.Helper()
	ctx := context.Background()
	drop := `DROP TABLE IF EXISTS audit_log, setting_blobs, settings, password_reset_tokens, recovery_codes, share_edit_backups, share_users, shares, user_items, key_values, changes, items, sessions, locks, users, schema_migrations`
	stmts := []string{drop + ` CASCADE`}
	if d.Dialect.Name() == "mysql" {
		stmts = []string{`SET FOREIGN_KEY_CHECKS=0`, drop, `SET FOREIGN_KEY_CHECKS=1`}
	}
	for _, stmt := range stmts {
		if _, err := d.Writer.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("drop tables (%s): %v", d.Dialect.Name(), err)
		}
	}
}

// bigBlob is a >4 MiB deterministic binary payload (every byte value cycles
// through), sized to trip the copier's early blob-bytes batch flush and to
// prove large note resources survive each backend's packet limits.
func bigBlob() []byte {
	b := make([]byte, 4600000)
	for i := range b {
		b[i] = byte(i % 251)
	}
	return b
}

// seedSimulatedNotes fills a migrated SQLite database with a realistic
// Joplin-style note dataset: users in every flag state (2FA, disabled,
// forced password change), notes with serialized-props tails, binary and
// empty resources, a >4 MiB attachment, a change log with counter gaps
// (rows were deleted), shares in both types, and every remaining table
// populated. Text values include unicode, quotes and backslashes to catch
// escaping bugs.
func seedSimulatedNotes(t *testing.T, d *DB) {
	t.Helper()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := d.Writer.Exec(q, args...); err != nil {
			t.Fatalf("seed: %s: %v", q, err)
		}
	}

	note := []byte("Meeting notes 📝 管理\n\n- [ ] migrate database\n- backslash \\ and 'single' and \"double\" quotes\n\nid: 0a1b2c3d4e5f60718293a4b5c6d7e8f9\nparent_id: f9e8d7c6b5a49382716053f4e3d2c1b0\ncreated_time: 2026-07-01T12:00:00.000Z\nupdated_time: 2026-07-02T08:30:00.000Z\nis_conflict: 0\nlatitude: 0.00000000\nmarkup_language: 1\ntype_: 1")
	binRes := append([]byte{0x00, 0x01, 0xFF, 0xFE, 0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A}, []byte("\x00binary\x00resource\xf0\x9f\x98\x80")...)
	big := bigBlob()

	exec(`INSERT INTO users (id, email, password_hash, full_name, is_admin, enabled, max_item_size, created_time, updated_time, totp_secret, totp_enabled, totp_required, max_total_size, total_size, last_totp_step, must_change_password, max_note_width) VALUES
		('u1admin000000000000000000000001', 'Admin@Example.com', '$2a$10$adminhash', 'Ada Admin 管理者', 1, 1, 0, 1751000000001, 1753000000001, 'ZW5jcnlwdGVkLXRvdHA=', 1, 0, 1073741824, ?, 55555, 0, 720),
		('u2member00000000000000000000002', 'bela@example.com', '$2a$10$memberhash', 'Béla O''Brien \ 😀', 0, 1, 10485760, 1751000000002, 1753000000002, '', 0, 1, 0, ?, 0, 1, 0),
		('u3locked00000000000000000000003', 'locked@example.com', '$2a$10$lockedhash', '', 0, 0, 0, 1751000000003, 1753000000003, '', 0, 0, 0, 0, 0, 0, 0)`,
		int64(len(note)+len(binRes)+len(big)), int64(len(note)))

	exec(`INSERT INTO items (id, user_id, name, content, content_size, jop_id, jop_parent_id, jop_share_id, jop_type, jop_encryption_applied, jop_updated_time, created_time, updated_time) VALUES
		('i1000000000000000000000000000001', 'u1admin000000000000000000000001', '0a1b2c3d4e5f60718293a4b5c6d7e8f9.md', ?, ?, '0a1b2c3d4e5f60718293a4b5c6d7e8f9', 'f9e8d7c6b5a49382716053f4e3d2c1b0', '', 1, 0, 1753000000000, 1751000000010, 1753000000010),
		('i2000000000000000000000000000002', 'u1admin000000000000000000000001', '.resource/aaaabbbbccccddddeeeeffff00001111', ?, ?, '', '', '', 0, 0, 0, 1751000000011, 1753000000011),
		('i3000000000000000000000000000003', 'u1admin000000000000000000000001', '.resource/bigbigbigbigbigbigbigbig00002222', ?, ?, '', '', '', 0, 0, 0, 1751000000012, 1753000000012),
		('i4000000000000000000000000000004', 'u2member00000000000000000000002', '11112222333344445555666677778888.md', ?, ?, '11112222333344445555666677778888', '', 'sh1publish0000000000000000000001', 1, 1, 1753000000001, 1751000000013, 1753000000013),
		('i5000000000000000000000000000005', 'u2member00000000000000000000002', 'info.json', ?, 0, '', '', '', 0, 0, 0, 1751000000014, 1753000000014)`,
		note, int64(len(note)), binRes, int64(len(binRes)), big, int64(len(big)), note, int64(len(note)), []byte{})

	exec(`INSERT INTO sessions (id, user_id, kind, csrf_token, created_time, updated_time) VALUES
		('s1000000000000000000000000000001', 'u1admin000000000000000000000001', 1, 'csrf-token-1', 1753000000020, 1753000000021),
		('s2000000000000000000000000000002', 'u2member00000000000000000000002', 2, '', 1753000000022, 1753000000023)`)

	exec(`INSERT INTO recovery_codes (id, user_id, code_hash, used, created_time) VALUES
		('rc100000000000000000000000000001', 'u1admin000000000000000000000001', '$2a$10$rchash1', 0, 1753000000030),
		('rc200000000000000000000000000002', 'u1admin000000000000000000000001', '$2a$10$rchash2', 1, 1753000000031)`)

	exec(`INSERT INTO password_reset_tokens (id, user_id, token_hash, used, expires_time, created_time) VALUES
		('pr100000000000000000000000000001', 'u2member00000000000000000000002', 'a1b2c3sha256hex', 0, 1753100000000, 1753000000040),
		('pr200000000000000000000000000002', 'u2member00000000000000000000002', 'd4e5f6sha256hex', 1, 1753100000001, 1753000000041)`)

	// Change log with explicit counters, then delete a few rows so the
	// surviving counters have gaps — exactly what a real server accumulates
	// and exactly what a naive re-numbering copy would corrupt.
	for c := 1; c <= 12; c++ {
		exec(`INSERT INTO changes (counter, id, user_id, item_id, item_name, type, created_time, previous_share_id) VALUES (?, ?, 'u1admin000000000000000000000001', 'i1000000000000000000000000000001', '0a1b2c3d4e5f60718293a4b5c6d7e8f9.md', ?, ?, ?)`,
			c, fmt.Sprintf("ch%030d", c), 1+c%3, 1753000000100+c, map[bool]string{true: "sh1publish0000000000000000000001", false: ""}[c%4 == 0])
	}
	exec(`DELETE FROM changes WHERE counter IN (3, 4, 7)`)

	exec(`INSERT INTO locks (user_id, lock_type, client_type, client_id, id, updated_time) VALUES
		('u1admin000000000000000000000001', 1, 1, 'desktop-1', 'lk100000000000000000000000000001', 1753000000200),
		('u2member00000000000000000000002', 2, 3, 'cli-1', 'lk200000000000000000000000000002', 1753000000201)`)

	exec(`INSERT INTO user_items (id, user_id, item_id, created_time, updated_time) VALUES
		(1, 'u1admin000000000000000000000001', 'i1000000000000000000000000000001', 1753000000300, 1753000000301),
		(2, 'u1admin000000000000000000000001', 'i2000000000000000000000000000002', 1753000000302, 1753000000303),
		(5, 'u2member00000000000000000000002', 'i4000000000000000000000000000004', 1753000000304, 1753000000305),
		(9, 'u2member00000000000000000000002', 'i1000000000000000000000000000001', 1753000000306, 1753000000307)`)

	exec(`INSERT INTO shares (id, owner_id, item_id, type, folder_id, note_id, master_key_id, is_recursive, password_hash, expires_time, created_time, updated_time, password_plain, allow_recipient_publish, allow_anonymous_edit, suspended) VALUES
		('sh1publish0000000000000000000001', 'u2member00000000000000000000002', 'i4000000000000000000000000000004', 1, '', '11112222333344445555666677778888', '', 0, '$2a$10$linkpass', 1760000000000, 1753000000400, 1753000000401, 's3cret!link', 0, 1, 1),
		('sh2folder00000000000000000000002', 'u1admin000000000000000000000001', 'i1000000000000000000000000000001', 3, 'f9e8d7c6b5a49382716053f4e3d2c1b0', '', 'mk10000000000000000000000000001', 1, '', 0, 1753000000402, 1753000000403, '', 1, 0, 0)`)

	exec(`INSERT INTO share_users (id, share_id, user_id, status, master_key, can_write, created_time, updated_time) VALUES
		('su100000000000000000000000000001', 'sh2folder00000000000000000000002', 'u2member00000000000000000000002', 1, '{"encryptionMethod":4,"content":"sealed"}', 1, 1753000000500, 1753000000501),
		('su200000000000000000000000000002', 'sh2folder00000000000000000000002', 'u3locked00000000000000000000003', 0, '', 0, 1753000000502, 1753000000503)`)

	exec(`DELETE FROM key_values`)
	exec(`INSERT INTO key_values (kv_key, value, updated_time) VALUES
		('share_sync.cursor', '12', 1753000000600),
		('retention.last_run', '1753000000000', 1753000000601)`)

	exec(`INSERT INTO settings (skey, svalue, updated_time) VALUES
		('features.web_jex_export', 'true', 1753000000700),
		('branding.title', 'Curtis Notes — 笔记', 1753000000701),
		('backup.interval_value', '12', 1753000000702)`)

	exec(`INSERT INTO audit_log (id, actor_user_id, actor_email, action, target, detail, ip, created_time) VALUES
		(1, 'u1admin000000000000000000000001', 'Admin@Example.com', 'user.add', 'bela@example.com', '{"admin":false}', '192.168.1.50', 1753000000800),
		(2, 'u2member00000000000000000000002', 'bela@example.com', 'auth.login', '', 'password + "quotes" \ path', '2001:db8::1', 1753000000801),
		(10, '', '', 'auth.fail', 'unknown@example.com', '', '203.0.113.9', 1753000000802)`)

	exec(`INSERT INTO setting_blobs (skey, mime, content, updated_time) VALUES ('branding.logo.1', 'image/png', ?, 1753000000900)`, binRes)

	exec(`INSERT INTO share_edit_backups (share_id, body, source_updated_time, created_time) VALUES ('sh1publish0000000000000000000001', ?, 1753000000013, 1753000001000)`, note)
}

// dumpAll reads every copied table into a normalized text form (bools as
// 0/1, blobs/text as raw strings) so dumps from different backends compare
// byte-for-byte with reflect.DeepEqual.
func dumpAll(t *testing.T, d *DB) map[string][][]string {
	t.Helper()
	out := map[string][][]string{}
	for _, spec := range copyTables {
		colNames := make([]string, len(spec.cols))
		for i, c := range spec.cols {
			colNames[i] = c.name
		}
		q := "SELECT " + strings.Join(colNames, ", ") + " FROM " + spec.name + " ORDER BY " + spec.orderBy
		rows, err := d.Reader.Query(q)
		if err != nil {
			t.Fatalf("dump %s: %v", spec.name, err)
		}
		var table [][]string
		raw := make([]any, len(spec.cols))
		ptrs := make([]any, len(spec.cols))
		for i := range raw {
			ptrs[i] = &raw[i]
		}
		for rows.Next() {
			if err := rows.Scan(ptrs...); err != nil {
				rows.Close()
				t.Fatalf("dump %s: %v", spec.name, err)
			}
			row := make([]string, len(spec.cols))
			for i, c := range spec.cols {
				v, err := convertValue(spec, c, raw[i], false)
				if err != nil {
					rows.Close()
					t.Fatalf("dump %s: %v", spec.name, err)
				}
				switch x := v.(type) {
				case string:
					row[i] = x
				case []byte:
					row[i] = string(x)
				case int64:
					row[i] = strconv.FormatInt(x, 10)
				default:
					rows.Close()
					t.Fatalf("dump %s.%s: unexpected %T", spec.name, c.name, v)
				}
			}
			table = append(table, row)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			t.Fatalf("dump %s: %v", spec.name, err)
		}
		rows.Close()
		out[spec.name] = table
	}
	return out
}

// checkSequences proves the target's auto-increment state was advanced past
// the copied cursor maxima: a fresh insert into each auto-increment table
// must be assigned a value strictly above the copied maximum, not collide
// with (or restart below) it.
func checkSequences(t *testing.T, d *DB) {
	t.Helper()
	ctx := context.Background()
	inserts := map[string]struct {
		col  string
		stmt string
		args []any
	}{
		"changes": {"counter",
			`INSERT INTO changes (id, user_id, item_id, item_name, type, created_time, previous_share_id) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			[]any{"chseqcheck0000000000000000000001", "u1admin000000000000000000000001", "i1000000000000000000000000000001", "x.md", 1, 1753000002000, ""}},
		"user_items": {"id",
			`INSERT INTO user_items (user_id, item_id, created_time, updated_time) VALUES (?, ?, ?, ?)`,
			[]any{"u3locked00000000000000000000003", "i1000000000000000000000000000001", 1753000002001, 1753000002001}},
		"audit_log": {"id",
			`INSERT INTO audit_log (actor_user_id, actor_email, action, target, detail, ip, created_time) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			[]any{"", "", "seq.check", "", "", "", 1753000002002}},
	}
	for table, ins := range inserts {
		var before int64
		if err := d.Reader.QueryRowContext(ctx,
			fmt.Sprintf("SELECT COALESCE(MAX(%s), 0) FROM %s", ins.col, table)).Scan(&before); err != nil {
			t.Fatalf("%s: max before: %v", table, err)
		}
		if _, err := d.Writer.ExecContext(ctx, d.Dialect.Rebind(ins.stmt), ins.args...); err != nil {
			t.Fatalf("%s: post-copy insert: %v", table, err)
		}
		var after int64
		if err := d.Reader.QueryRowContext(ctx,
			fmt.Sprintf("SELECT COALESCE(MAX(%s), 0) FROM %s", ins.col, table)).Scan(&after); err != nil {
			t.Fatalf("%s: max after: %v", table, err)
		}
		if after <= before {
			t.Errorf("%s: fresh insert got %s %d, want > copied max %d (sequence not advanced)", table, ins.col, after, before)
		}
		if _, err := d.Writer.ExecContext(ctx, d.Dialect.Rebind(
			fmt.Sprintf("DELETE FROM %s WHERE %s = ?", table, ins.col)), after); err != nil {
			t.Fatalf("%s: cleanup: %v", table, err)
		}
	}
}

// TestCopySpecMatchesSchema pins the copy table specs to the live SQLite
// schema: every table (bar schema_migrations) must be listed, and every
// listed column set must exactly match the migrated schema. A new migration
// that adds a table or column fails this test until the spec learns it.
func TestCopySpecMatchesSchema(t *testing.T) {
	d := openTestSQLite(t)
	ctx := context.Background()

	live := map[string]bool{}
	rows, err := d.Reader.QueryContext(ctx,
		`SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' AND name != 'schema_migrations'`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		live[name] = true
	}
	rows.Close()

	spec := map[string]bool{}
	for _, ts := range copyTables {
		spec[ts.name] = true
	}
	for name := range live {
		if !spec[name] {
			t.Errorf("table %s exists in the schema but is missing from copyTables — data would be silently dropped", name)
		}
	}
	for name := range spec {
		if !live[name] {
			t.Errorf("copyTables lists %s, which does not exist in the schema", name)
		}
	}

	for _, ts := range copyTables {
		liveCols := map[string]bool{}
		rows, err := d.Reader.QueryContext(ctx, "PRAGMA table_info("+ts.name+")")
		if err != nil {
			t.Fatalf("%s: %v", ts.name, err)
		}
		for rows.Next() {
			var cid, notnull, pk int
			var name, ctype string
			var dflt any
			if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
				t.Fatalf("%s: %v", ts.name, err)
			}
			liveCols[name] = true
		}
		rows.Close()
		specCols := map[string]bool{}
		for _, c := range ts.cols {
			specCols[c.name] = true
		}
		for c := range liveCols {
			if !specCols[c] {
				t.Errorf("%s.%s exists in the schema but not in the copy spec", ts.name, c)
			}
		}
		for c := range specCols {
			if !liveCols[c] {
				t.Errorf("copy spec lists %s.%s, which does not exist", ts.name, c)
			}
		}
	}
}

// TestCopyMatrix exercises every supported migration direction with a
// simulated note database: sqlite→sqlite always; the six cross-engine
// directions whenever the corresponding test servers are configured. For a
// non-SQLite source the seed data is staged through an initial sqlite→engine
// copy, then the direction under test runs and the two databases' full
// normalized dumps must be identical, after which the target must hand out
// fresh auto-increment values above the copied cursors.
func TestCopyMatrix(t *testing.T) {
	ctx := context.Background()
	engines := []string{"sqlite", "postgres", "mysql"}
	for _, from := range engines {
		for _, to := range engines {
			if from == to && from != "sqlite" {
				continue // one test server per engine; same-server copy is meaningless
			}
			t.Run(from+"_to_"+to, func(t *testing.T) {
				src := openTestEngine(t, from)
				dst := openTestEngine(t, to)

				if from == "sqlite" {
					seedSimulatedNotes(t, src)
				} else {
					stage := openTestSQLite(t)
					seedSimulatedNotes(t, stage)
					if _, err := Copy(ctx, stage, src, CopyOptions{}); err != nil {
						t.Fatalf("stage seed into %s: %v", from, err)
					}
				}

				// Small batches force multi-batch inserts; the >4 MiB
				// resource additionally forces a blob-bytes early flush.
				counts, err := Copy(ctx, src, dst, CopyOptions{BatchRows: 3})
				if err != nil {
					t.Fatalf("copy %s -> %s: %v", from, to, err)
				}
				for _, c := range counts {
					if c.Source != c.Target {
						t.Errorf("%s: source %d rows, target %d", c.Table, c.Source, c.Target)
					}
				}
				if got, want := dumpAll(t, dst), dumpAll(t, src); !reflect.DeepEqual(got, want) {
					for table, wantRows := range want {
						if !reflect.DeepEqual(got[table], wantRows) {
							t.Errorf("table %s differs after copy", table)
						}
					}
				}
				checkSequences(t, dst)
			})
		}
	}
}

// TestCopyRefusesNonEmptyTarget checks the safety interlock: a target
// holding any data is refused without Force, and Force wipes it completely
// (no survivors merged into the copied dataset).
func TestCopyRefusesNonEmptyTarget(t *testing.T) {
	ctx := context.Background()
	src := openTestSQLite(t)
	seedSimulatedNotes(t, src)
	dst := openTestSQLite(t)
	if _, err := dst.Writer.Exec(`INSERT INTO users (id, email, password_hash, full_name, is_admin, enabled, max_item_size, created_time, updated_time, totp_secret, totp_enabled, totp_required, max_total_size, total_size, last_totp_step, must_change_password, max_note_width) VALUES ('old0000000000000000000000000001', 'old@example.com', 'x', '', 0, 1, 0, 1, 1, '', 0, 0, 0, 0, 0, 0, 0)`); err != nil {
		t.Fatal(err)
	}

	if _, err := Copy(ctx, src, dst, CopyOptions{}); err == nil || !strings.Contains(err.Error(), "not empty") {
		t.Fatalf("want not-empty refusal, got %v", err)
	}

	if _, err := Copy(ctx, src, dst, CopyOptions{Force: true}); err != nil {
		t.Fatalf("force copy: %v", err)
	}
	var n int64
	if err := dst.Reader.QueryRow(`SELECT COUNT(*) FROM users WHERE id = 'old0000000000000000000000000001'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("pre-existing target row survived a --force copy")
	}
	if !reflect.DeepEqual(dumpAll(t, dst), dumpAll(t, src)) {
		t.Errorf("dumps differ after force copy")
	}
}

// TestCopySchemaVersionMismatch checks that a target on a different schema
// version is refused before anything is written.
func TestCopySchemaVersionMismatch(t *testing.T) {
	ctx := context.Background()
	src := openTestSQLite(t)
	seedSimulatedNotes(t, src)
	dst := openTestSQLite(t)
	if _, err := dst.Writer.Exec(`DELETE FROM schema_migrations WHERE version = (SELECT MAX(version) FROM schema_migrations)`); err != nil {
		t.Fatal(err)
	}
	if _, err := Copy(ctx, src, dst, CopyOptions{}); err == nil || !strings.Contains(err.Error(), "schema version mismatch") {
		t.Fatalf("want schema version mismatch, got %v", err)
	}
}

// TestCopyUninitializedSource checks that an empty, never-migrated source is
// refused rather than "successfully" copying nothing over a real target.
func TestCopyUninitializedSource(t *testing.T) {
	ctx := context.Background()
	src, err := OpenSQLite(filepath.Join(t.TempDir(), "fresh.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { src.Close() })
	dst := openTestSQLite(t)
	if _, err := Copy(ctx, src, dst, CopyOptions{}); err == nil {
		t.Fatal("want error for uninitialized source, got nil")
	}
}
