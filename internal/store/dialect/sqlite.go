package dialect

import (
	"errors"
	"strings"

	sqlite "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// SQLite is the dialect for modernc.org/sqlite (the embedded default backend).
type SQLite struct{}

func (SQLite) Name() string { return "sqlite" }

// Rebind is the identity: SQLite uses "?" placeholders natively.
func (SQLite) Rebind(query string) string { return query }

func (SQLite) Upsert(table string, insertCols, conflictCols, updateCols []string) string {
	set := make([]string, len(updateCols))
	for i, c := range updateCols {
		set[i] = c + " = excluded." + c
	}
	return "INSERT INTO " + table + " (" + strings.Join(insertCols, ", ") + ") VALUES (" +
		placeholders(len(insertCols)) + ") ON CONFLICT (" + strings.Join(conflictCols, ", ") +
		") DO UPDATE SET " + strings.Join(set, ", ")
}

func (SQLite) InsertIgnore(table string, cols, conflictCols []string) string {
	return "INSERT INTO " + table + " (" + strings.Join(cols, ", ") + ") VALUES (" +
		placeholders(len(cols)) + ") ON CONFLICT (" + strings.Join(conflictCols, ", ") + ") DO NOTHING"
}

func (SQLite) EmptyBlob() string { return "X''" }

func (SQLite) ForUpdate() string { return "" }

func (SQLite) IsUniqueViolation(err error) bool {
	var e *sqlite.Error
	if errors.As(err, &e) {
		code := e.Code()
		return code == sqlite3.SQLITE_CONSTRAINT_UNIQUE || code == sqlite3.SQLITE_CONSTRAINT_PRIMARYKEY
	}
	return false
}

func (SQLite) IsRetryable(err error) bool {
	var e *sqlite.Error
	if errors.As(err, &e) {
		code := e.Code()
		return code == sqlite3.SQLITE_BUSY || code == sqlite3.SQLITE_LOCKED
	}
	return false
}

// placeholders returns "?, ?, ..." with n markers.
func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.TrimSuffix(strings.Repeat("?, ", n), ", ")
}
