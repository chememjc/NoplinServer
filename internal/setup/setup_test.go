package setup

import (
	"path/filepath"
	"testing"

	"curtisanalytical.com/noplin/internal/config"
)

func testKey() []byte {
	k := make([]byte, 32)
	for i := range k {
		k[i] = byte(i)
	}
	return k
}

func TestBootstrapRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bootstrap.json.enc")
	in := Bootstrap{Driver: "postgres", DSN: "postgres://u:p@h/db", MaxConns: 15}
	if err := Save(path, testKey(), in); err != nil {
		t.Fatal(err)
	}
	out, ok, err := Load(path, testKey())
	if err != nil || !ok {
		t.Fatalf("Load = ok=%v err=%v", ok, err)
	}
	if out != in {
		t.Fatalf("round-trip mismatch: %+v != %+v", out, in)
	}
}

func TestBootstrapMissing(t *testing.T) {
	_, ok, err := Load(filepath.Join(t.TempDir(), "nope.enc"), testKey())
	if err != nil || ok {
		t.Fatalf("missing bootstrap should be (_, false, nil), got ok=%v err=%v", ok, err)
	}
}

func TestBootstrapWrongKeyFails(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bootstrap.json.enc")
	if err := Save(path, testKey(), Bootstrap{Driver: "mysql", DSN: "x"}); err != nil {
		t.Fatal(err)
	}
	wrong := make([]byte, 32)
	if _, _, err := Load(path, wrong); err == nil {
		t.Fatal("decrypt with the wrong key must fail")
	}
}

func TestRequired(t *testing.T) {
	sqlite := config.Default() // driver sqlite
	if Required(sqlite, false) {
		t.Fatal("sqlite is always usable; setup must not be required")
	}
	ext := config.Default()
	ext.DB.Driver = "postgres"
	ext.DB.DSN = ""
	if !Required(ext, false) {
		t.Fatal("external driver with empty DSN and no bootstrap should require setup")
	}
	if Required(ext, true) {
		t.Fatal("an existing bootstrap file suppresses setup mode")
	}
	ext.DB.DSN = "postgres://..."
	if Required(ext, false) {
		t.Fatal("external driver with a DSN should not require setup")
	}
	force := config.Default()
	force.Setup.RequireWizard = true
	if !Required(force, false) {
		t.Fatal("require_wizard should force setup when no bootstrap exists")
	}
}

// TestWizardTestConnectionSQLite exercises the wizard's connection test against
// the always-available SQLite backend (external backends are covered by the
// store conformance suite, not here).
func TestWizardTestConnectionSQLite(t *testing.T) {
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	wz := NewWizard(cfg, testKey(), nil)
	if _, err := wz.testConnection(Bootstrap{Driver: "sqlite"}); err != nil {
		t.Fatalf("sqlite test connection should succeed: %v", err)
	}
}
