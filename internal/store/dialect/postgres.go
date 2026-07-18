package dialect

import (
	"errors"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
)

// Postgres is the dialect for PostgreSQL via pgx/v5 (database/sql driver
// name "pgx", see internal/db).
type Postgres struct{}

func (Postgres) Name() string { return "postgres" }

// Rebind rewrites canonical "?" placeholders to "$1", "$2", ... in order.
// The store contains no "?" inside string literals, so a straight
// left-to-right scan is correct.
func (Postgres) Rebind(query string) string {
	if !strings.Contains(query, "?") {
		return query
	}
	var b strings.Builder
	b.Grow(len(query) + 8)
	n := 0
	for i := 0; i < len(query); i++ {
		if query[i] == '?' {
			n++
			b.WriteByte('$')
			b.WriteString(strconv.Itoa(n))
			continue
		}
		b.WriteByte(query[i])
	}
	return b.String()
}

func (Postgres) Upsert(table string, insertCols, conflictCols, updateCols []string) string {
	set := make([]string, len(updateCols))
	for i, c := range updateCols {
		set[i] = c + " = EXCLUDED." + c
	}
	return "INSERT INTO " + table + " (" + strings.Join(insertCols, ", ") + ") VALUES (" +
		placeholders(len(insertCols)) + ") ON CONFLICT (" + strings.Join(conflictCols, ", ") +
		") DO UPDATE SET " + strings.Join(set, ", ")
}

func (Postgres) InsertIgnore(table string, cols, conflictCols []string) string {
	return "INSERT INTO " + table + " (" + strings.Join(cols, ", ") + ") VALUES (" +
		placeholders(len(cols)) + ") ON CONFLICT (" + strings.Join(conflictCols, ", ") + ") DO NOTHING"
}

func (Postgres) EmptyBlob() string { return "''::bytea" }

func (Postgres) ForUpdate() string { return " FOR UPDATE" }

// pgCode extracts the SQLSTATE code from err, if err (or something it wraps)
// is a *pgconn.PgError.
func pgCode(err error) (string, bool) {
	var e *pgconn.PgError
	if errors.As(err, &e) {
		return e.Code, true
	}
	return "", false
}

func (Postgres) IsUniqueViolation(err error) bool {
	code, ok := pgCode(err)
	return ok && code == "23505" // unique_violation
}

func (Postgres) IsRetryable(err error) bool {
	code, ok := pgCode(err)
	if !ok {
		return false
	}
	return code == "40001" || // serialization_failure
		code == "40P01" // deadlock_detected
}
