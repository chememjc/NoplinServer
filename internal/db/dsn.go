// DSN password injection for the postgres and mysql drivers.
//
// db.password / db.password_file supply the database password separately from
// the DSN (the file form is how docker/k8s secrets arrive), so DSNs can live
// in env vars and compose files without embedding credentials. The password is
// injected here, at open time, using each driver's own DSN machinery — never
// by string concatenation of the secret into a serialized DSN, which would
// corrupt passwords containing DSN metacharacters.
package db

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"

	"github.com/go-sql-driver/mysql"

	"curtisanalytical.com/noplin/internal/config"
)

// resolvePassword returns the effective DB password from cfg.Password or
// cfg.PasswordFile, and whether one is configured at all. File contents have
// trailing newlines trimmed (exactly what the official postgres/mariadb image
// entrypoints do with their *_PASSWORD_FILE via $(< file)), so a file written
// with echo, an editor, or CRLF line endings yields the same password on both
// sides; leading/inner whitespace is preserved (legal password characters).
func resolvePassword(cfg config.DBConfig) (string, bool, error) {
	if cfg.Password != "" {
		return cfg.Password, true, nil
	}
	if cfg.PasswordFile != "" {
		b, err := os.ReadFile(cfg.PasswordFile)
		if err != nil {
			return "", false, fmt.Errorf("db: read db.password_file: %w", err)
		}
		return strings.TrimRight(string(b), "\r\n"), true, nil
	}
	return "", false, nil
}

// resolvePostgresDSN returns cfg.DSN with the configured password injected,
// replacing any password already embedded there. pgx accepts two DSN forms and
// this mirrors pgconn's own classification: a postgres:// or postgresql://
// prefix selects URL parsing, anything else is keyword/value form.
func resolvePostgresDSN(cfg config.DBConfig) (string, error) {
	pw, ok, err := resolvePassword(cfg)
	if err != nil || !ok {
		return cfg.DSN, err
	}
	if strings.HasPrefix(cfg.DSN, "postgres://") || strings.HasPrefix(cfg.DSN, "postgresql://") {
		u, err := url.Parse(cfg.DSN)
		if err != nil {
			return "", fmt.Errorf("db: parse postgres dsn: %w", err)
		}
		if u.User != nil && u.User.Username() != "" {
			// url.UserPassword percent-encodes on String(), so arbitrary
			// password bytes survive the round-trip through pgconn's URL
			// parser.
			u.User = url.UserPassword(u.User.Username(), pw)
			return u.String(), nil
		}
		// No username in the DSN: pgconn falls back to $PGUSER or the OS user,
		// and writing an empty userinfo would set user="" explicitly and
		// suppress that fallback. Carry the password as a query parameter
		// instead — url.Values.Encode percent-encodes it the same way.
		q := u.Query()
		q.Set("password", pw)
		u.RawQuery = q.Encode()
		return u.String(), nil
	}
	// Keyword/value form. pgconn applies duplicate keys in order, so a
	// password appended last overrides any password= already in the DSN —
	// the same "configured password wins" semantics as the URL branch.
	return cfg.DSN + " password=" + quotePGValue(pw), nil
}

// quotePGValue quotes s as a keyword/value connection-string value
// (single-quoted, backslash-escaped) per the libpq/pgconn grammar. Always
// quoting handles empty strings and whitespace uniformly.
func quotePGValue(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `'`, `\'`)
	return "'" + s + "'"
}

// mysqlConfig parses cfg.DSN, enforces Noplin's parseTime/collation rules
// (see openMySQL's doc comment), and injects the configured password into the
// parsed driver config. The caller opens via mysql.NewConnector, never
// re-serializing with FormatDSN — FormatDSN writes the password unescaped, so
// a password containing DSN metacharacters (@ / ( ...) would produce a DSN
// that no longer parses.
func mysqlConfig(cfg config.DBConfig) (*mysql.Config, error) {
	dc, err := mysql.ParseDSN(cfg.DSN)
	if err != nil {
		return nil, fmt.Errorf("db: parse mysql dsn: %w", err)
	}
	if dc.ParseTime {
		return nil, fmt.Errorf("db: mysql dsn must not set parseTime=true (got parseTime=true); Noplin reads timestamps as int64 unix-ms")
	}
	if dc.Collation == "" {
		dc.Collation = "utf8mb4_bin"
	} else if dc.Collation != "utf8mb4_bin" {
		return nil, fmt.Errorf("db: mysql dsn collation must be utf8mb4_bin, got %q", dc.Collation)
	}
	// Neutralize the DSN parameters that hand the database server power over
	// this process. These are forced off rather than rejected because there is
	// no legitimate reason for Noplin to enable any of them, and a silent
	// override is safer than an error an operator might work around:
	//
	//   - AllowAllFiles makes the client honor LOAD DATA LOCAL INFILE for any
	//     path the *server* names. A malicious or compromised MySQL endpoint
	//     can then read arbitrary files the process can reach — the AES key
	//     that decrypts every stored TOTP secret, the bootstrap file, mounted
	//     Docker secrets, /proc/self/environ.
	//   - AllowCleartextPasswords sends the database password in the clear to
	//     whatever answered the handshake.
	//   - MultiStatements turns any future single-statement injection into
	//     stacked statements.
	dc.AllowAllFiles = false
	dc.AllowCleartextPasswords = false
	dc.MultiStatements = false
	// Refuse transport downgrades to a non-local server. "skip-verify"
	// encrypts but authenticates nothing, so it stops no active attacker.
	if isDowngradedMySQLTLS(dc.TLSConfig) && !isLoopbackAddr(dc.Addr) {
		return nil, fmt.Errorf("db: mysql dsn tls=%q is unsafe for the non-local server %q: use tls=true or a registered TLS config", dc.TLSConfig, dc.Addr)
	}
	if pw, ok, err := resolvePassword(cfg); err != nil {
		return nil, err
	} else if ok {
		dc.Passwd = pw
	}
	return dc, nil
}

// isDowngradedMySQLTLS reports whether a DSN's tls= parameter disables
// transport security or its verification. Named/registered TLS configs and
// "true" are left alone.
func isDowngradedMySQLTLS(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "false", "skip-verify", "preferred":
		return true
	}
	return false
}

// isLoopbackAddr reports whether a MySQL DSN address targets the local host,
// where an unverified transport is not meaningfully exposed. Unix sockets
// (empty Addr with the "unix" net) count as local.
func isLoopbackAddr(addr string) bool {
	if addr == "" {
		return true
	}
	host := addr
	if h, _, err := net.SplitHostPort(addr); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	// A unix socket path.
	return strings.HasPrefix(host, "/")
}

// InsecureTransportWarning returns a human-readable warning when the
// configured database connection would carry credentials and note content
// unencrypted to a host that is not local, or "" when the transport is fine.
//
// This is a warning rather than a hard failure because the shipped
// deployments legitimately use an unencrypted transport: a loopback socket, or
// a private Docker network the operator controls. What must not happen
// silently is the same `sslmode=disable` line being copy-pasted with a remote
// host, which sends the database password and every note over the open
// internet.
func InsecureTransportWarning(cfg config.DBConfig) string {
	switch cfg.Driver {
	case "postgres":
		host, mode := postgresHostAndSSLMode(cfg.DSN)
		if host == "" || isLoopbackAddr(host) {
			return ""
		}
		switch strings.ToLower(mode) {
		case "", "disable", "allow", "prefer":
			return fmt.Sprintf("database connection to %q uses sslmode=%q: credentials and note content "+
				"travel unencrypted. Use sslmode=verify-full for a remote server.", host, mode)
		}
	case "mysql":
		dc, err := mysql.ParseDSN(cfg.DSN)
		if err != nil || isLoopbackAddr(dc.Addr) {
			return ""
		}
		if dc.TLSConfig == "" || isDowngradedMySQLTLS(dc.TLSConfig) {
			return fmt.Sprintf("database connection to %q has TLS disabled or unverified: credentials and "+
				"note content travel unencrypted. Use tls=true for a remote server.", dc.Addr)
		}
	}
	return ""
}

// postgresHostAndSSLMode extracts the host and sslmode from either pgconn DSN
// form. It is best-effort: an unparseable DSN yields an empty host, which the
// caller treats as "nothing to warn about" (the connection will fail anyway).
func postgresHostAndSSLMode(dsn string) (host, sslmode string) {
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		u, err := url.Parse(dsn)
		if err != nil {
			return "", ""
		}
		return u.Hostname(), u.Query().Get("sslmode")
	}
	for _, field := range strings.Fields(dsn) {
		k, v, ok := strings.Cut(field, "=")
		if !ok {
			continue
		}
		v = strings.Trim(v, "'\"")
		switch strings.ToLower(k) {
		case "host":
			host = v
		case "sslmode":
			sslmode = v
		}
	}
	return host, sslmode
}
