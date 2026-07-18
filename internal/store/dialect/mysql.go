package dialect

import (
	"errors"
	"strings"

	"github.com/go-sql-driver/mysql"
)

// MySQL is the dialect for MySQL/MariaDB via go-sql-driver/mysql (database/sql
// driver name "mysql", see internal/db).
type MySQL struct{}

func (MySQL) Name() string { return "mysql" }

// Rebind is the identity: MySQL uses "?" placeholders natively.
func (MySQL) Rebind(query string) string { return query }

func (MySQL) Upsert(table string, insertCols, conflictCols, updateCols []string) string {
	// conflictCols is unused: MySQL infers the conflicting unique/primary key
	// from the row itself rather than naming it in the statement.
	set := make([]string, len(updateCols))
	for i, c := range updateCols {
		set[i] = c + " = VALUES(" + c + ")"
	}
	return "INSERT INTO " + table + " (" + strings.Join(insertCols, ", ") + ") VALUES (" +
		placeholders(len(insertCols)) + ") ON DUPLICATE KEY UPDATE " + strings.Join(set, ", ")
}

func (MySQL) InsertIgnore(table string, cols, conflictCols []string) string {
	// conflictCols is unused for the same reason as Upsert.
	return "INSERT IGNORE INTO " + table + " (" + strings.Join(cols, ", ") + ") VALUES (" +
		placeholders(len(cols)) + ")"
}

func (MySQL) EmptyBlob() string { return "_binary ''" }

func (MySQL) ForUpdate() string { return " FOR UPDATE" }

// mysqlErr extracts the *mysql.MySQLError from err, if any.
func mysqlErr(err error) (*mysql.MySQLError, bool) {
	var e *mysql.MySQLError
	if errors.As(err, &e) {
		return e, true
	}
	return nil, false
}

func (MySQL) IsUniqueViolation(err error) bool {
	e, ok := mysqlErr(err)
	return ok && e.Number == 1062 // ER_DUP_ENTRY
}

func (MySQL) IsRetryable(err error) bool {
	e, ok := mysqlErr(err)
	if !ok {
		return false
	}
	return e.Number == 1213 || // ER_LOCK_DEADLOCK
		e.Number == 1205 // ER_LOCK_WAIT_TIMEOUT
}
