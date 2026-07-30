package db

import (
	"context"
	"fmt"
	"strconv"
	"strings"
)

// Cross-engine data copy: streams every data table from one open database
// into another (already-migrated) one, preserving row values exactly. The
// copy is table-spec driven — the specs below are the single source of truth
// for what gets copied and how each column's value is coerced between the
// backends' Go representations (TestCopySpecMatchesSchema pins them to the
// live schema so a new migration cannot silently drift past them).

type colKind int

const (
	kText colKind = iota // TEXT / VARCHAR
	kInt                 // INTEGER / BIGINT (all *_time columns are unix ms)
	kBlob                // BLOB / BYTEA / LONGBLOB
	kBool                // BOOLEAN on postgres, 0/1 integer elsewhere
)

type column struct {
	name string
	kind colKind
}

type tableSpec struct {
	name    string
	cols    []column
	orderBy string // deterministic scan order (primary key)
	autoInc string // identity/autoincrement column ("" = none)
}

// copyTables lists every data table in a foreign-key-safe insert order:
// users first, then the tables referencing users(id), then the rest.
// schema_migrations is deliberately absent — the target's own Migrate owns it.
var copyTables = []tableSpec{
	{name: "users", orderBy: "id", cols: []column{
		{"id", kText}, {"email", kText}, {"password_hash", kText}, {"full_name", kText},
		{"is_admin", kBool}, {"enabled", kBool}, {"max_item_size", kInt},
		{"created_time", kInt}, {"updated_time", kInt},
		{"totp_secret", kText}, {"totp_enabled", kBool}, {"totp_required", kBool},
		{"max_total_size", kInt}, {"total_size", kInt}, {"last_totp_step", kInt},
		{"must_change_password", kBool}, {"max_note_width", kInt},
	}},
	{name: "items", orderBy: "id", cols: []column{
		{"id", kText}, {"user_id", kText}, {"name", kText}, {"content", kBlob},
		{"content_size", kInt}, {"jop_id", kText}, {"jop_parent_id", kText},
		{"jop_share_id", kText}, {"jop_type", kInt}, {"jop_encryption_applied", kBool},
		{"jop_updated_time", kInt}, {"created_time", kInt}, {"updated_time", kInt},
	}},
	{name: "sessions", orderBy: "id", cols: []column{
		{"id", kText}, {"user_id", kText}, {"kind", kInt}, {"csrf_token", kText},
		{"created_time", kInt}, {"updated_time", kInt},
	}},
	{name: "recovery_codes", orderBy: "id", cols: []column{
		{"id", kText}, {"user_id", kText}, {"code_hash", kText}, {"used", kBool},
		{"created_time", kInt},
	}},
	{name: "password_reset_tokens", orderBy: "id", cols: []column{
		{"id", kText}, {"user_id", kText}, {"token_hash", kText}, {"used", kBool},
		{"expires_time", kInt}, {"created_time", kInt},
	}},
	{name: "changes", orderBy: "counter", autoInc: "counter", cols: []column{
		{"counter", kInt}, {"id", kText}, {"user_id", kText}, {"item_id", kText},
		{"item_name", kText}, {"type", kInt}, {"created_time", kInt},
		{"previous_share_id", kText},
	}},
	{name: "locks", orderBy: "user_id, lock_type, client_type, client_id", cols: []column{
		{"user_id", kText}, {"lock_type", kInt}, {"client_type", kInt},
		{"client_id", kText}, {"id", kText}, {"updated_time", kInt},
	}},
	{name: "user_items", orderBy: "id", autoInc: "id", cols: []column{
		{"id", kInt}, {"user_id", kText}, {"item_id", kText},
		{"created_time", kInt}, {"updated_time", kInt},
	}},
	{name: "shares", orderBy: "id", cols: []column{
		{"id", kText}, {"owner_id", kText}, {"item_id", kText}, {"type", kInt},
		{"folder_id", kText}, {"note_id", kText}, {"master_key_id", kText},
		{"is_recursive", kBool}, {"password_hash", kText}, {"expires_time", kInt},
		{"created_time", kInt}, {"updated_time", kInt}, {"password_plain", kText},
		{"allow_recipient_publish", kBool}, {"allow_anonymous_edit", kBool},
		{"suspended", kBool},
	}},
	{name: "share_users", orderBy: "id", cols: []column{
		{"id", kText}, {"share_id", kText}, {"user_id", kText}, {"status", kInt},
		{"master_key", kText}, {"can_write", kBool},
		{"created_time", kInt}, {"updated_time", kInt},
	}},
	{name: "key_values", orderBy: "kv_key", cols: []column{
		{"kv_key", kText}, {"value", kText}, {"updated_time", kInt},
	}},
	{name: "settings", orderBy: "skey", cols: []column{
		{"skey", kText}, {"svalue", kText}, {"updated_time", kInt},
	}},
	{name: "audit_log", orderBy: "id", autoInc: "id", cols: []column{
		{"id", kInt}, {"actor_user_id", kText}, {"actor_email", kText},
		{"action", kText}, {"target", kText}, {"detail", kText}, {"ip", kText},
		{"created_time", kInt},
	}},
	{name: "setting_blobs", orderBy: "skey", cols: []column{
		{"skey", kText}, {"mime", kText}, {"content", kBlob}, {"updated_time", kInt},
	}},
	{name: "share_edit_backups", orderBy: "share_id", cols: []column{
		{"share_id", kText}, {"body", kBlob}, {"source_updated_time", kInt},
		{"created_time", kInt},
	}},
}

// CopyTableNames returns the data tables Copy transfers, in copy order
// (for dry-run listings; schema_migrations is not included).
func CopyTableNames() []string {
	names := make([]string, len(copyTables))
	for i, t := range copyTables {
		names[i] = t.name
	}
	return names
}

type CopyOptions struct {
	// BatchRows caps rows per INSERT batch (default 500). A batch also
	// flushes early once its accumulated blob bytes pass maxBatchBlobBytes,
	// so note-content batches stay under MySQL's default max_allowed_packet.
	BatchRows int
	// Force wipes a non-empty target instead of refusing.
	Force bool
	// Log receives per-table progress lines (nil = silent).
	Log func(format string, args ...any)
}

// TableCount is the post-copy verification row for one table.
type TableCount struct {
	Table          string
	Source, Target int64
}

const (
	defaultBatchRows  = 500
	maxBatchBlobBytes = 4 << 20 // stay well under MySQL's default 16 MiB packet
)

// Copy streams all data tables from src into dst, which must already be
// migrated to the same schema version as src. Every value is preserved
// exactly — including the changes.counter / user_items.id / audit_log.id
// cursors that Joplin clients' delta pagination depends on; the target's
// sequences are advanced past the copied maxima afterwards. The source is
// never written. Unless opts.Force is set, a target holding data is refused
// (the migration-seeded key_values row does not count). Returns per-table
// source/target row counts after verifying they match.
func Copy(ctx context.Context, src, dst *DB, opts CopyOptions) ([]TableCount, error) {
	if opts.BatchRows <= 0 {
		opts.BatchRows = defaultBatchRows
	}
	logf := opts.Log
	if logf == nil {
		logf = func(string, ...any) {}
	}

	srcVer, err := currentSchemaVersion(ctx, src)
	if err != nil {
		return nil, fmt.Errorf("copy: source schema version: %w", err)
	}
	if srcVer == 0 {
		return nil, fmt.Errorf("copy: source database is uninitialized (schema version 0)")
	}
	dstVer, err := currentSchemaVersion(ctx, dst)
	if err != nil {
		return nil, fmt.Errorf("copy: target schema version: %w", err)
	}
	if srcVer != dstVer {
		return nil, fmt.Errorf("copy: schema version mismatch (source %d, target %d); run `noplin migrate` against the source with this binary first", srcVer, dstVer)
	}
	if pending, err := dst.Pending(ctx); err != nil {
		return nil, fmt.Errorf("copy: target pending migrations: %w", err)
	} else if len(pending) > 0 {
		return nil, fmt.Errorf("copy: target has %d unapplied migrations", len(pending))
	}

	if !opts.Force {
		for _, t := range copyTables {
			// key_values is seeded by migration 0002, so a fresh target is
			// not empty there; it is wiped and recopied like everything else.
			if t.name == "key_values" {
				continue
			}
			n, err := countRows(ctx, dst, t.name)
			if err != nil {
				return nil, err
			}
			if n > 0 {
				return nil, fmt.Errorf("copy: target table %s is not empty (%d rows); use --force to overwrite", t.name, n)
			}
		}
	}

	if err := wipeTarget(ctx, dst); err != nil {
		return nil, err
	}

	for _, t := range copyTables {
		n, err := copyTable(ctx, src, dst, t, opts.BatchRows)
		if err != nil {
			return nil, fmt.Errorf("copy: table %s: %w", t.name, err)
		}
		logf("copied %-22s %d rows", t.name, n)
	}

	if err := fixSequences(ctx, dst); err != nil {
		return nil, err
	}
	return verify(ctx, src, dst)
}

func currentSchemaVersion(ctx context.Context, d *DB) (int, error) {
	var v int
	err := d.Reader.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&v)
	return v, err
}

func countRows(ctx context.Context, d *DB, table string) (int64, error) {
	var n int64
	err := d.Reader.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&n)
	return n, err
}

// wipeTarget deletes all rows from every data table in one transaction,
// children before parents so the SQLite foreign keys never trip. DELETE is
// used over TRUNCATE because it is the one form all three backends accept
// inside a transaction without FK ceremony.
func wipeTarget(ctx context.Context, dst *DB) error {
	tx, err := dst.Writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	for i := len(copyTables) - 1; i >= 0; i-- {
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+copyTables[i].name); err != nil {
			tx.Rollback()
			return fmt.Errorf("copy: wipe %s: %w", copyTables[i].name, err)
		}
	}
	return tx.Commit()
}

// insertStmt renders a multi-row INSERT for spec in dst's placeholder style.
// PostgreSQL identity columns are GENERATED ALWAYS, so tables with an autoInc
// column need OVERRIDING SYSTEM VALUE to accept the copied cursor values.
func insertStmt(d *DB, spec tableSpec, rows int) string {
	var sb strings.Builder
	sb.WriteString("INSERT INTO ")
	sb.WriteString(spec.name)
	sb.WriteString(" (")
	for i, c := range spec.cols {
		if i > 0 {
			sb.WriteString(", ")
		}
		sb.WriteString(c.name)
	}
	sb.WriteString(")")
	if spec.autoInc != "" && d.Dialect.Name() == "postgres" {
		sb.WriteString(" OVERRIDING SYSTEM VALUE")
	}
	sb.WriteString(" VALUES ")
	row := "(?" + strings.Repeat(", ?", len(spec.cols)-1) + ")"
	for i := 0; i < rows; i++ {
		if i > 0 {
			sb.WriteString(", ")
		}
		sb.WriteString(row)
	}
	return d.Dialect.Rebind(sb.String())
}

// convertValue normalizes one scanned source value for insertion into dst.
// Coercion is driven by the declared column kind, not the scanned Go type,
// because go-sql-driver/mysql returns []byte for every column over the text
// protocol (parameterless queries), regardless of the column's SQL type.
func convertValue(spec tableSpec, c column, v any, dstIsPostgres bool) (any, error) {
	switch c.kind {
	case kText:
		switch x := v.(type) {
		case string:
			return x, nil
		case []byte:
			return string(x), nil
		}
	case kInt:
		switch x := v.(type) {
		case int64:
			return x, nil
		case []byte:
			return strconv.ParseInt(string(x), 10, 64)
		}
	case kBlob:
		switch x := v.(type) {
		case []byte:
			if x == nil {
				// A zero-length blob can scan back as a nil slice, which the
				// drivers would write as NULL; the columns are NOT NULL.
				return []byte{}, nil
			}
			return x, nil
		case string:
			return []byte(x), nil
		}
	case kBool:
		var b bool
		switch x := v.(type) {
		case bool:
			b = x
		case int64:
			b = x != 0
		case []byte:
			n, err := strconv.ParseInt(string(x), 10, 64)
			if err != nil {
				return nil, fmt.Errorf("%s.%s: bad bool %q", spec.name, c.name, x)
			}
			b = n != 0
		default:
			return nil, fmt.Errorf("%s.%s: unsupported bool type %T", spec.name, c.name, v)
		}
		if dstIsPostgres {
			return b, nil
		}
		if b {
			return int64(1), nil
		}
		return int64(0), nil
	}
	return nil, fmt.Errorf("%s.%s: unsupported source value type %T", spec.name, c.name, v)
}

// copyTable streams one table from src to dst in batched insert transactions
// and returns the number of rows copied.
func copyTable(ctx context.Context, src, dst *DB, spec tableSpec, batchRows int) (int64, error) {
	colNames := make([]string, len(spec.cols))
	for i, c := range spec.cols {
		colNames[i] = c.name
	}
	query := "SELECT " + strings.Join(colNames, ", ") + " FROM " + spec.name +
		" ORDER BY " + spec.orderBy
	rows, err := src.Reader.QueryContext(ctx, query)
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	dstIsPostgres := dst.Dialect.Name() == "postgres"
	var (
		batch     [][]any
		blobBytes int
		copied    int64
	)
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		args := make([]any, 0, len(batch)*len(spec.cols))
		for _, r := range batch {
			args = append(args, r...)
		}
		tx, err := dst.Writer.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, insertStmt(dst, spec, len(batch)), args...); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		copied += int64(len(batch))
		batch = batch[:0]
		blobBytes = 0
		return nil
	}

	raw := make([]any, len(spec.cols))
	ptrs := make([]any, len(spec.cols))
	for i := range raw {
		ptrs[i] = &raw[i]
	}
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return copied, err
		}
		vals := make([]any, len(spec.cols))
		for i, c := range spec.cols {
			v, err := convertValue(spec, c, raw[i], dstIsPostgres)
			if err != nil {
				return copied, err
			}
			vals[i] = v
			if c.kind == kBlob {
				blobBytes += len(v.([]byte))
			}
		}
		batch = append(batch, vals)
		if len(batch) >= batchRows || blobBytes >= maxBatchBlobBytes {
			if err := flush(); err != nil {
				return copied, err
			}
		}
	}
	if err := rows.Err(); err != nil {
		return copied, err
	}
	return copied, flush()
}

// fixSequences advances the target's auto-increment state past the copied
// maxima so the next insert cannot collide with a copied cursor value.
// SQLite maintains sqlite_sequence itself on explicit rowid inserts, so only
// the server backends need work here.
func fixSequences(ctx context.Context, dst *DB) error {
	for _, t := range copyTables {
		if t.autoInc == "" {
			continue
		}
		switch dst.Dialect.Name() {
		case "postgres":
			q := fmt.Sprintf(
				`SELECT setval(pg_get_serial_sequence('%s', '%s'), (SELECT COALESCE(MAX(%s), 0) + 1 FROM %s), false)`,
				t.name, t.autoInc, t.autoInc, t.name)
			if _, err := dst.Writer.ExecContext(ctx, q); err != nil {
				return fmt.Errorf("copy: reset %s sequence: %w", t.name, err)
			}
		case "mysql":
			var max int64
			if err := dst.Reader.QueryRowContext(ctx,
				fmt.Sprintf("SELECT COALESCE(MAX(%s), 0) FROM %s", t.autoInc, t.name)).Scan(&max); err != nil {
				return fmt.Errorf("copy: read %s max: %w", t.name, err)
			}
			if max > 0 {
				if _, err := dst.Writer.ExecContext(ctx,
					fmt.Sprintf("ALTER TABLE %s AUTO_INCREMENT = %d", t.name, max+1)); err != nil {
					return fmt.Errorf("copy: bump %s auto_increment: %w", t.name, err)
				}
			}
		}
	}
	return nil
}

// verify re-counts every table on both sides and cross-checks the two values
// a migration must not corrupt: total item content bytes and the change-log
// head (clients' delta cursors point into it).
func verify(ctx context.Context, src, dst *DB) ([]TableCount, error) {
	counts := make([]TableCount, 0, len(copyTables))
	var mismatched []string
	for _, t := range copyTables {
		sn, err := countRows(ctx, src, t.name)
		if err != nil {
			return nil, err
		}
		dn, err := countRows(ctx, dst, t.name)
		if err != nil {
			return nil, err
		}
		counts = append(counts, TableCount{Table: t.name, Source: sn, Target: dn})
		if sn != dn {
			mismatched = append(mismatched, t.name)
		}
	}
	if len(mismatched) > 0 {
		return counts, fmt.Errorf("copy: row count mismatch in %s", strings.Join(mismatched, ", "))
	}
	for _, check := range []struct{ label, query string }{
		{"items content bytes", "SELECT COALESCE(SUM(content_size), 0) FROM items"},
		{"change-log head", "SELECT COALESCE(MAX(counter), 0) FROM changes"},
	} {
		var sv, dv int64
		if err := src.Reader.QueryRowContext(ctx, check.query).Scan(&sv); err != nil {
			return counts, err
		}
		if err := dst.Reader.QueryRowContext(ctx, check.query).Scan(&dv); err != nil {
			return counts, err
		}
		if sv != dv {
			return counts, fmt.Errorf("copy: %s mismatch (source %d, target %d)", check.label, sv, dv)
		}
	}
	return counts, nil
}
