// Package dialect isolates the handful of SQL differences between the
// database backends Noplin supports (SQLite, PostgreSQL, MySQL/MariaDB).
//
// All queries in the store are written once in a canonical form using "?"
// placeholders and no backend-specific syntax; the Dialect renders the few
// genuinely divergent constructs (placeholder style, upsert, insert-ignore,
// empty-blob literal, row locking) and classifies driver errors.
package dialect

// Dialect renders backend-specific SQL fragments and classifies errors.
// Implementations must be safe for concurrent use.
type Dialect interface {
	// Name is "sqlite", "postgres" or "mysql".
	Name() string

	// Rebind converts a canonical query written with "?" placeholders to the
	// backend's native placeholder style. It is the identity for SQLite and
	// MySQL; PostgreSQL rewrites to $1, $2, ... A "?" inside a string literal
	// is unsupported by convention (the store contains none).
	Rebind(query string) string

	// Upsert renders an INSERT that updates updateCols on a uniqueness
	// conflict over conflictCols.
	Upsert(table string, insertCols, conflictCols, updateCols []string) string

	// InsertIgnore renders an INSERT that silently skips rows conflicting on
	// conflictCols. Load-bearing for idempotent user_items fan-out.
	InsertIgnore(table string, cols, conflictCols []string) string

	// EmptyBlob is the SQL literal for a zero-length blob, used to select a
	// placeholder in metadata-only item queries.
	EmptyBlob() string

	// ForUpdate is the row-locking clause appended to a SELECT inside a write
	// transaction ("" for SQLite, whose single writer already serializes).
	ForUpdate() string

	// IsUniqueViolation reports whether err is a unique-constraint violation.
	IsUniqueViolation(err error) bool

	// IsRetryable reports whether err is a transient serialization/deadlock/
	// busy failure that a write transaction should retry.
	IsRetryable(err error) bool
}
