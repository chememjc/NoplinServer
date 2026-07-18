package dialect

import "testing"

func TestSQLiteRebind(t *testing.T) {
	d := SQLite{}
	in := `SELECT * FROM t WHERE a = ? AND b = ?`
	if got := d.Rebind(in); got != in {
		t.Fatalf("SQLite.Rebind should be identity, got %q", got)
	}
}

func TestMySQLRebind(t *testing.T) {
	d := MySQL{}
	in := `SELECT * FROM t WHERE a = ? AND b = ?`
	if got := d.Rebind(in); got != in {
		t.Fatalf("MySQL.Rebind should be identity, got %q", got)
	}
}

func TestPostgresRebind(t *testing.T) {
	d := Postgres{}
	cases := []struct{ in, want string }{
		{`SELECT 1`, `SELECT 1`},
		{`SELECT * FROM t WHERE a = ?`, `SELECT * FROM t WHERE a = $1`},
		{`SELECT * FROM t WHERE a = ? AND b = ? AND c = ?`,
			`SELECT * FROM t WHERE a = $1 AND b = $2 AND c = $3`},
		{`INSERT INTO t (a,b,c) VALUES (?,?,?)`, `INSERT INTO t (a,b,c) VALUES ($1,$2,$3)`},
	}
	for _, c := range cases {
		if got := d.Rebind(c.in); got != c.want {
			t.Errorf("Rebind(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestSQLiteUpsert(t *testing.T) {
	d := SQLite{}
	got := d.Upsert("locks", []string{"user_id", "id", "updated_time"}, []string{"user_id"}, []string{"updated_time"})
	want := "INSERT INTO locks (user_id, id, updated_time) VALUES (?, ?, ?) ON CONFLICT (user_id) DO UPDATE SET updated_time = excluded.updated_time"
	if got != want {
		t.Errorf("Upsert = %q, want %q", got, want)
	}
}

func TestSQLiteInsertIgnore(t *testing.T) {
	d := SQLite{}
	got := d.InsertIgnore("t", []string{"a", "b"}, []string{"a"})
	want := "INSERT INTO t (a, b) VALUES (?, ?) ON CONFLICT (a) DO NOTHING"
	if got != want {
		t.Errorf("InsertIgnore = %q, want %q", got, want)
	}
}

func TestPostgresUpsert(t *testing.T) {
	d := Postgres{}
	got := d.Upsert("locks", []string{"user_id", "id", "updated_time"}, []string{"user_id"}, []string{"updated_time"})
	want := "INSERT INTO locks (user_id, id, updated_time) VALUES (?, ?, ?) ON CONFLICT (user_id) DO UPDATE SET updated_time = EXCLUDED.updated_time"
	if got != want {
		t.Errorf("Upsert = %q, want %q", got, want)
	}
}

func TestPostgresInsertIgnore(t *testing.T) {
	d := Postgres{}
	got := d.InsertIgnore("t", []string{"a", "b"}, []string{"a"})
	want := "INSERT INTO t (a, b) VALUES (?, ?) ON CONFLICT (a) DO NOTHING"
	if got != want {
		t.Errorf("InsertIgnore = %q, want %q", got, want)
	}
}

func TestMySQLUpsert(t *testing.T) {
	d := MySQL{}
	got := d.Upsert("locks", []string{"user_id", "id", "updated_time"}, []string{"user_id"}, []string{"updated_time"})
	want := "INSERT INTO locks (user_id, id, updated_time) VALUES (?, ?, ?) ON DUPLICATE KEY UPDATE updated_time = VALUES(updated_time)"
	if got != want {
		t.Errorf("Upsert = %q, want %q", got, want)
	}
}

func TestMySQLInsertIgnore(t *testing.T) {
	d := MySQL{}
	got := d.InsertIgnore("t", []string{"a", "b"}, []string{"a"})
	want := "INSERT IGNORE INTO t (a, b) VALUES (?, ?)"
	if got != want {
		t.Errorf("InsertIgnore = %q, want %q", got, want)
	}
}

func TestEmptyBlobAndForUpdate(t *testing.T) {
	cases := []struct {
		d             Dialect
		wantEmptyBlob string
		wantForUpdate string
	}{
		{SQLite{}, "X''", ""},
		{Postgres{}, "''::bytea", " FOR UPDATE"},
		{MySQL{}, "_binary ''", " FOR UPDATE"},
	}
	for _, c := range cases {
		if got := c.d.EmptyBlob(); got != c.wantEmptyBlob {
			t.Errorf("%s.EmptyBlob() = %q, want %q", c.d.Name(), got, c.wantEmptyBlob)
		}
		if got := c.d.ForUpdate(); got != c.wantForUpdate {
			t.Errorf("%s.ForUpdate() = %q, want %q", c.d.Name(), got, c.wantForUpdate)
		}
	}
}

func TestIsUniqueViolationNilAndUnknown(t *testing.T) {
	for _, d := range []Dialect{SQLite{}, Postgres{}, MySQL{}} {
		if d.IsUniqueViolation(nil) {
			t.Errorf("%s: nil error must not be a unique violation", d.Name())
		}
		if d.IsRetryable(nil) {
			t.Errorf("%s: nil error must not be retryable", d.Name())
		}
	}
}
