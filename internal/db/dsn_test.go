package db

import (
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"curtisanalytical.com/noplin/internal/config"
)

// writePasswordFile writes contents to a temp file and returns its path.
func writePasswordFile(t *testing.T, contents string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "password")
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatalf("write password file: %v", err)
	}
	return path
}

func TestResolvePassword(t *testing.T) {
	tests := []struct {
		name     string
		cfg      func(t *testing.T) config.DBConfig
		wantPass string
		wantOK   bool
		wantErr  bool
	}{
		{
			name: "password field set",
			cfg: func(t *testing.T) config.DBConfig {
				return config.DBConfig{Password: "swordfish"}
			},
			wantPass: "swordfish",
			wantOK:   true,
		},
		{
			name: "file with trailing LF",
			cfg: func(t *testing.T) config.DBConfig {
				return config.DBConfig{PasswordFile: writePasswordFile(t, "secret\n")}
			},
			wantPass: "secret",
			wantOK:   true,
		},
		{
			name: "file with trailing CRLF",
			cfg: func(t *testing.T) config.DBConfig {
				return config.DBConfig{PasswordFile: writePasswordFile(t, "secret\r\n")}
			},
			wantPass: "secret",
			wantOK:   true,
		},
		{
			name: "file with multiple trailing newlines",
			cfg: func(t *testing.T) config.DBConfig {
				return config.DBConfig{PasswordFile: writePasswordFile(t, "secret\n\n\n")}
			},
			wantPass: "secret",
			wantOK:   true,
		},
		{
			name: "file with no trailing newline",
			cfg: func(t *testing.T) config.DBConfig {
				return config.DBConfig{PasswordFile: writePasswordFile(t, "secret")}
			},
			wantPass: "secret",
			wantOK:   true,
		},
		{
			name: "file preserves leading, inner and trailing spaces, only newlines trimmed",
			cfg: func(t *testing.T) config.DBConfig {
				return config.DBConfig{PasswordFile: writePasswordFile(t, "  spaced pass \n")}
			},
			wantPass: "  spaced pass ",
			wantOK:   true,
		},
		{
			name: "password_file missing path errors",
			cfg: func(t *testing.T) config.DBConfig {
				return config.DBConfig{PasswordFile: filepath.Join(t.TempDir(), "does-not-exist")}
			},
			wantErr: true,
		},
		{
			name: "neither set",
			cfg: func(t *testing.T) config.DBConfig {
				return config.DBConfig{}
			},
			wantPass: "",
			wantOK:   false,
		},
		{
			name: "password field takes precedence when both set",
			cfg: func(t *testing.T) config.DBConfig {
				return config.DBConfig{
					Password:     "winner",
					PasswordFile: writePasswordFile(t, "loser\n"),
				}
			},
			wantPass: "winner",
			wantOK:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := tt.cfg(t)
			pw, ok, err := resolvePassword(cfg)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("resolvePassword() error = nil, want error")
				}
				return
			}
			if err != nil {
				t.Fatalf("resolvePassword() unexpected error: %v", err)
			}
			if ok != tt.wantOK {
				t.Errorf("ok = %v, want %v", ok, tt.wantOK)
			}
			if pw != tt.wantPass {
				t.Errorf("password = %q, want %q", pw, tt.wantPass)
			}
		})
	}
}

func TestResolvePostgresDSN(t *testing.T) {
	tests := []struct {
		name         string
		cfg          func(t *testing.T) config.DBConfig
		wantDSN      string // when non-empty, asserted with exact string equality
		wantPassword string // round-tripped through pgconn.ParseConfig (unless noPassword)
		wantUser     string // asserted via pgconn round-trip when checkUser is set
		checkUser    bool
		noPassword   bool // when true, cfg has no password configured; expect cfg.DSN unchanged
	}{
		{
			name: "url form injects password alongside existing user",
			cfg: func(t *testing.T) config.DBConfig {
				return config.DBConfig{
					DSN:      "postgres://noplin@db:5432/noplin?sslmode=disable",
					Password: "p@ss w'ord%",
				}
			},
			wantPassword: "p@ss w'ord%",
			wantUser:     "noplin",
			checkUser:    true,
		},
		{
			name: "url form replaces existing embedded password",
			cfg: func(t *testing.T) config.DBConfig {
				return config.DBConfig{
					DSN:      "postgres://noplin:old@db:5432/noplin",
					Password: "new",
				}
			},
			wantPassword: "new",
			wantUser:     "noplin",
			checkUser:    true,
		},
		{
			name: "postgresql scheme prefix works the same",
			cfg: func(t *testing.T) config.DBConfig {
				return config.DBConfig{
					DSN:      "postgresql://noplin:old@db:5432/noplin",
					Password: "new",
				}
			},
			wantPassword: "new",
			wantUser:     "noplin",
			checkUser:    true,
		},
		{
			name: "url form with no userinfo gets password injected",
			cfg: func(t *testing.T) config.DBConfig {
				return config.DBConfig{
					DSN:      "postgres://db:5432/noplin",
					Password: "injected",
				}
			},
			wantPassword: "injected",
		},
		{
			name: "keyword form appends quoted password",
			cfg: func(t *testing.T) config.DBConfig {
				return config.DBConfig{
					DSN:      "host=db user=noplin sslmode=disable",
					Password: "pw",
				}
			},
			wantDSN:      "host=db user=noplin sslmode=disable password='pw'",
			wantPassword: "pw",
		},
		{
			name: "keyword form password with quote and backslash escaped",
			cfg: func(t *testing.T) config.DBConfig {
				return config.DBConfig{
					DSN:      "host=db user=noplin sslmode=disable",
					Password: `p\w'x`,
				}
			},
			wantDSN:      `host=db user=noplin sslmode=disable password='p\\w\'x'`,
			wantPassword: `p\w'x`,
		},
		{
			name: "keyword form with existing password= has ours appended last and winning",
			cfg: func(t *testing.T) config.DBConfig {
				return config.DBConfig{
					DSN:      "host=db user=noplin password=old sslmode=disable",
					Password: "new",
				}
			},
			wantDSN:      "host=db user=noplin password=old sslmode=disable password='new'",
			wantPassword: "new",
		},
		{
			name: "no password configured returns url dsn unchanged",
			cfg: func(t *testing.T) config.DBConfig {
				return config.DBConfig{DSN: "postgres://noplin@db:5432/noplin?sslmode=disable"}
			},
			noPassword: true,
			wantDSN:    "postgres://noplin@db:5432/noplin?sslmode=disable",
		},
		{
			name: "no password configured returns keyword dsn unchanged",
			cfg: func(t *testing.T) config.DBConfig {
				return config.DBConfig{DSN: "host=db user=noplin sslmode=disable"}
			},
			noPassword: true,
			wantDSN:    "host=db user=noplin sslmode=disable",
		},
		{
			name: "password via password_file flows through",
			cfg: func(t *testing.T) config.DBConfig {
				return config.DBConfig{
					DSN:          "host=db user=noplin sslmode=disable",
					PasswordFile: writePasswordFile(t, "filepw\n"),
				}
			},
			wantDSN:      "host=db user=noplin sslmode=disable password='filepw'",
			wantPassword: "filepw",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := tt.cfg(t)
			got, err := resolvePostgresDSN(cfg)
			if err != nil {
				t.Fatalf("resolvePostgresDSN() unexpected error: %v", err)
			}

			if tt.noPassword {
				if got != cfg.DSN {
					t.Errorf("dsn = %q, want byte-identical to cfg.DSN %q", got, cfg.DSN)
				}
				return
			}

			if tt.wantDSN != "" && got != tt.wantDSN {
				t.Errorf("dsn = %q, want %q", got, tt.wantDSN)
			}

			// Every non-error, password-configured case must also round-trip
			// through the real consumer (pgconn), proving the DSN we hand to
			// the driver actually carries the intended password.
			cc, err := pgconn.ParseConfig(got)
			if err != nil {
				t.Fatalf("pgconn.ParseConfig(%q) error: %v", got, err)
			}
			if cc.Password != tt.wantPassword {
				t.Errorf("pgconn round-trip password = %q, want %q", cc.Password, tt.wantPassword)
			}
			if tt.checkUser && cc.User != tt.wantUser {
				t.Errorf("pgconn round-trip user = %q, want %q", cc.User, tt.wantUser)
			}
		})
	}
}

func TestMySQLConfig(t *testing.T) {
	tests := []struct {
		name           string
		cfg            func(t *testing.T) config.DBConfig
		wantErr        string // substring expected in the error, if any
		wantPasswd     string
		wantCollation  string
		wantParseTime  bool
		wantUser       string
		checkParseTime bool
	}{
		{
			name: "password_file, explicit collation and parseTime=false",
			cfg: func(t *testing.T) config.DBConfig {
				return config.DBConfig{
					DSN:          "noplin@tcp(db:3306)/noplin?parseTime=false&collation=utf8mb4_bin",
					PasswordFile: writePasswordFile(t, "s3cret\n"),
				}
			},
			wantPasswd:     "s3cret",
			wantCollation:  "utf8mb4_bin",
			wantParseTime:  false,
			checkParseTime: true,
			wantUser:       "noplin",
		},
		{
			name: "collation absent defaults to utf8mb4_bin",
			cfg: func(t *testing.T) config.DBConfig {
				return config.DBConfig{DSN: "noplin@tcp(db:3306)/noplin"}
			},
			wantCollation: "utf8mb4_bin",
		},
		{
			name: "parseTime=true is rejected",
			cfg: func(t *testing.T) config.DBConfig {
				return config.DBConfig{DSN: "noplin@tcp(db:3306)/noplin?parseTime=true"}
			},
			wantErr: "parseTime",
		},
		{
			name: "non-binary collation is rejected",
			cfg: func(t *testing.T) config.DBConfig {
				return config.DBConfig{DSN: "noplin@tcp(db:3306)/noplin?collation=utf8mb4_general_ci"}
			},
			wantErr: "collation",
		},
		{
			name: "configured password overrides dsn-embedded password",
			cfg: func(t *testing.T) config.DBConfig {
				return config.DBConfig{
					DSN:      "noplin:old@tcp(db:3306)/noplin",
					Password: "new",
				}
			},
			wantPasswd: "new",
		},
		{
			name: "exotic password survives without FormatDSN corruption",
			cfg: func(t *testing.T) config.DBConfig {
				return config.DBConfig{
					DSN:      "noplin@tcp(db:3306)/noplin",
					Password: `p@ss/wo(rd'`,
				}
			},
			wantPasswd: `p@ss/wo(rd'`,
		},
		{
			name: "invalid dsn errors",
			cfg: func(t *testing.T) config.DBConfig {
				return config.DBConfig{DSN: "not a valid mysql dsn ((("}
			},
			wantErr: "parse mysql dsn",
		},
		{
			name: "no password configured leaves dsn-embedded password as-is",
			cfg: func(t *testing.T) config.DBConfig {
				return config.DBConfig{DSN: "noplin:embedded@tcp(db:3306)/noplin"}
			},
			wantPasswd: "embedded",
		},
		{
			name: "no password configured and none embedded stays empty",
			cfg: func(t *testing.T) config.DBConfig {
				return config.DBConfig{DSN: "noplin@tcp(db:3306)/noplin"}
			},
			wantPasswd: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := tt.cfg(t)
			dc, err := mysqlConfig(cfg)
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("mysqlConfig() error = nil, want error containing %q", tt.wantErr)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("mysqlConfig() error = %q, want it to contain %q", err.Error(), tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("mysqlConfig() unexpected error: %v", err)
			}
			if dc.Passwd != tt.wantPasswd {
				t.Errorf("Passwd = %q, want %q", dc.Passwd, tt.wantPasswd)
			}
			if tt.wantCollation != "" && dc.Collation != tt.wantCollation {
				t.Errorf("Collation = %q, want %q", dc.Collation, tt.wantCollation)
			}
			if tt.checkParseTime && dc.ParseTime != tt.wantParseTime {
				t.Errorf("ParseTime = %v, want %v", dc.ParseTime, tt.wantParseTime)
			}
			if tt.wantUser != "" && dc.User != tt.wantUser {
				t.Errorf("User = %q, want %q", dc.User, tt.wantUser)
			}
		})
	}
}

func TestMySQLDSNNeutralizesDangerousParameters(t *testing.T) {
	// A malicious MySQL endpoint can use LOAD DATA LOCAL INFILE to read any
	// file this process can reach, but only if the client agreed to it.
	dc, err := mysqlConfig(config.DBConfig{
		Driver: "mysql",
		DSN:    "u:p@tcp(db.example.com:3306)/noplin?collation=utf8mb4_bin&allowAllFiles=true&allowCleartextPasswords=true&multiStatements=true&tls=true",
	})
	if err != nil {
		t.Fatal(err)
	}
	if dc.AllowAllFiles {
		t.Error("allowAllFiles must be forced off: it grants the DB server arbitrary local file read")
	}
	if dc.AllowCleartextPasswords {
		t.Error("allowCleartextPasswords must be forced off")
	}
	if dc.MultiStatements {
		t.Error("multiStatements must be forced off")
	}
}

func TestMySQLDSNRejectsUnverifiedTLSToRemoteHost(t *testing.T) {
	for _, mode := range []string{"skip-verify", "false", "preferred"} {
		_, err := mysqlConfig(config.DBConfig{
			Driver: "mysql",
			DSN:    "u:p@tcp(db.example.com:3306)/noplin?collation=utf8mb4_bin&tls=" + mode,
		})
		if err == nil {
			t.Errorf("tls=%s to a remote host should be rejected", mode)
		}
	}
	// The same setting against a local server is fine: nothing is on the wire.
	for _, addr := range []string{"127.0.0.1:3306", "localhost:3306", "[::1]:3306"} {
		if _, err := mysqlConfig(config.DBConfig{
			Driver: "mysql",
			DSN:    "u:p@tcp(" + addr + ")/noplin?collation=utf8mb4_bin&tls=skip-verify",
		}); err != nil {
			t.Errorf("tls=skip-verify to %s should be allowed: %v", addr, err)
		}
	}
}

func TestPostgresURLWithoutUsernameKeepsPGUSERFallback(t *testing.T) {
	// Writing an empty userinfo would set user="" explicitly in pgconn and
	// suppress the $PGUSER / OS-user fallback, breaking an otherwise valid DSN.
	got, err := resolvePostgresDSN(config.DBConfig{
		Driver: "postgres", DSN: "postgres://db:5432/noplin", Password: "s3cr#t/pw",
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, "://:") {
		t.Fatalf("empty username was injected into the DSN: %q", got)
	}
	u, err := url.Parse(got)
	if err != nil {
		t.Fatal(err)
	}
	if u.User != nil {
		t.Fatalf("userinfo should be absent, got %q", u.User)
	}
	if u.Query().Get("password") != "s3cr#t/pw" {
		t.Fatalf("password not carried correctly: %q", u.Query().Get("password"))
	}

	// With a username present the userinfo form is still used.
	got, err = resolvePostgresDSN(config.DBConfig{
		Driver: "postgres", DSN: "postgres://alice@db:5432/noplin", Password: "s3cr#t/pw",
	})
	if err != nil {
		t.Fatal(err)
	}
	u, _ = url.Parse(got)
	if u.User.Username() != "alice" {
		t.Fatalf("username lost: %q", got)
	}
	if pw, _ := u.User.Password(); pw != "s3cr#t/pw" {
		t.Fatalf("password not injected into userinfo: %q", pw)
	}
}

func TestInsecureTransportWarning(t *testing.T) {
	cases := []struct {
		name string
		cfg  config.DBConfig
		warn bool
	}{
		{"remote postgres sslmode=disable", config.DBConfig{Driver: "postgres", DSN: "postgres://u@db.example.com:5432/n?sslmode=disable"}, true},
		{"remote postgres no sslmode", config.DBConfig{Driver: "postgres", DSN: "postgres://u@db.example.com:5432/n"}, true},
		{"remote postgres verify-full", config.DBConfig{Driver: "postgres", DSN: "postgres://u@db.example.com:5432/n?sslmode=verify-full"}, false},
		{"local postgres sslmode=disable", config.DBConfig{Driver: "postgres", DSN: "postgres://u@127.0.0.1:5432/n?sslmode=disable"}, false},
		{"kv form remote disable", config.DBConfig{Driver: "postgres", DSN: "host=db.example.com user=u sslmode=disable"}, true},
		{"kv form local disable", config.DBConfig{Driver: "postgres", DSN: "host=localhost user=u sslmode=disable"}, false},
		{"remote mysql no tls", config.DBConfig{Driver: "mysql", DSN: "u:p@tcp(db.example.com:3306)/n"}, true},
		{"remote mysql tls=true", config.DBConfig{Driver: "mysql", DSN: "u:p@tcp(db.example.com:3306)/n?tls=true"}, false},
		{"local mysql no tls", config.DBConfig{Driver: "mysql", DSN: "u:p@tcp(127.0.0.1:3306)/n"}, false},
		{"sqlite", config.DBConfig{Driver: "sqlite"}, false},
	}
	for _, tc := range cases {
		got := InsecureTransportWarning(tc.cfg) != ""
		if got != tc.warn {
			t.Errorf("%s: warning = %v, want %v", tc.name, got, tc.warn)
		}
	}
}
