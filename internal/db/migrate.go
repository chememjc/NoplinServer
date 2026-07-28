package db

import (
	"context"
	"embed"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

//go:embed migrations/sqlite/*.sql migrations/postgres/*.sql migrations/mysql/*.sql
var migrationFS embed.FS

type migration struct {
	version int
	name    string
	sql     string
}

func loadMigrations(dialectName string) ([]migration, error) {
	dir := "migrations/" + dialectName
	entries, err := migrationFS.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("no migrations for dialect %q: %w", dialectName, err)
	}
	var ms []migration
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".sql") {
			continue
		}
		numStr, _, ok := strings.Cut(name, "_")
		if !ok {
			return nil, fmt.Errorf("migration %s: name must be <version>_<description>.sql", name)
		}
		version, err := strconv.Atoi(numStr)
		if err != nil {
			return nil, fmt.Errorf("migration %s: bad version prefix: %w", name, err)
		}
		body, err := migrationFS.ReadFile(dir + "/" + name)
		if err != nil {
			return nil, err
		}
		ms = append(ms, migration{version: version, name: name, sql: string(body)})
	}
	sort.Slice(ms, func(i, j int) bool { return ms[i].version < ms[j].version })
	for i := 1; i < len(ms); i++ {
		if ms[i].version == ms[i-1].version {
			return nil, fmt.Errorf("duplicate migration version %d", ms[i].version)
		}
	}
	return ms, nil
}

// splitStatements splits a migration file's SQL on top-level ";" statement
// terminators. Migrations execute one statement per call rather than as a
// single multi-statement Exec, since the MySQL and PostgreSQL drivers don't
// support multiple statements in one query by default.
//
// A plain strings.Split on ";" is not safe: migration files have "--" line
// comments describing the schema, and a comment sentence containing a
// semicolon (e.g. "... pagination; id is the opaque cursor ...") would be
// split mid-comment. This scans the text tracking line-comment and
// single-quoted-string state so only real statement-terminating ";" split.
func splitStatements(sqlText string) []string {
	var out []string
	var cur strings.Builder
	inLineComment := false
	inString := false
	runes := []rune(sqlText)
	for i := 0; i < len(runes); i++ {
		c := runes[i]
		switch {
		case inLineComment:
			cur.WriteRune(c)
			if c == '\n' {
				inLineComment = false
			}
		case inString:
			cur.WriteRune(c)
			if c == '\'' {
				inString = false
			}
		case c == '-' && i+1 < len(runes) && runes[i+1] == '-':
			inLineComment = true
			cur.WriteRune(c)
		case c == '\'':
			inString = true
			cur.WriteRune(c)
		case c == ';':
			if s := strings.TrimSpace(cur.String()); s != "" {
				out = append(out, s)
			}
			cur.Reset()
		default:
			cur.WriteRune(c)
		}
	}
	if s := strings.TrimSpace(cur.String()); s != "" {
		out = append(out, s)
	}
	return out
}

// schemaMigrationsDDL is the bootstrap table tracking applied migrations,
// rendered per dialect (the auto-increment/serial styles differ enough that
// a single canonical statement isn't worth it for one small table).
func schemaMigrationsDDL(dialectName string) string {
	switch dialectName {
	case "postgres":
		return `CREATE TABLE IF NOT EXISTS schema_migrations (
			version INTEGER PRIMARY KEY, applied_time BIGINT NOT NULL)`
	case "mysql":
		return `CREATE TABLE IF NOT EXISTS schema_migrations (
			version INTEGER PRIMARY KEY, applied_time BIGINT NOT NULL) ENGINE=InnoDB`
	default: // sqlite
		return `CREATE TABLE IF NOT EXISTS schema_migrations (
			version INTEGER PRIMARY KEY, applied_time INTEGER NOT NULL)`
	}
}

// Pending reports the file names of migrations for d.Dialect that have not
// been applied yet, in the order Migrate would run them. It performs no
// writes: if the schema_migrations bootstrap table does not exist yet (a
// fresh database), every migration is pending.
func (d *DB) Pending(ctx context.Context) ([]string, error) {
	ms, err := loadMigrations(d.Dialect.Name())
	if err != nil {
		return nil, err
	}
	applied := map[int]bool{}
	rows, err := d.Reader.QueryContext(ctx, `SELECT version FROM schema_migrations`)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var v int
			if err := rows.Scan(&v); err != nil {
				return nil, err
			}
			applied[v] = true
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	// A query error here means the bootstrap table is missing (Migrate has
	// never run), so nothing is applied and all migrations are pending.
	var names []string
	for _, m := range ms {
		if !applied[m.version] {
			names = append(names, m.name)
		}
	}
	return names, nil
}

// Migrate applies all pending migrations for d.Dialect, each in its own
// transaction.
func (d *DB) Migrate(ctx context.Context) error {
	name := d.Dialect.Name()
	if _, err := d.Writer.ExecContext(ctx, schemaMigrationsDDL(name)); err != nil {
		return err
	}
	ms, err := loadMigrations(name)
	if err != nil {
		return err
	}
	applied := map[int]bool{}
	rows, err := d.Writer.QueryContext(ctx, `SELECT version FROM schema_migrations`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			rows.Close()
			return err
		}
		applied[v] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	insertVersion := d.Dialect.Rebind(
		`INSERT INTO schema_migrations (version, applied_time) VALUES (?, ?)`)

	for _, m := range ms {
		if applied[m.version] {
			continue
		}
		tx, err := d.Writer.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		for _, stmt := range splitStatements(m.sql) {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				tx.Rollback()
				return fmt.Errorf("migration %s: %w", m.name, err)
			}
		}
		if _, err := tx.ExecContext(ctx, insertVersion, m.version, time.Now().UnixMilli()); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %s: record: %w", m.name, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("migration %s: commit: %w", m.name, err)
		}
	}
	return nil
}
