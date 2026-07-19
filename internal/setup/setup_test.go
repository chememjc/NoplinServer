package setup

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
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

// armedWizard builds a wizard with a persisted one-time token and returns it
// along with an httptest server over its handler.
func armedWizard(t *testing.T) (*Wizard, string, *httptest.Server) {
	t.Helper()
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	wz := NewWizard(cfg, testKey(), nil)
	token, err := wz.ArmToken()
	if err != nil {
		t.Fatalf("ArmToken: %v", err)
	}
	// The token is persisted 0600 to the data dir.
	if b, err := os.ReadFile(cfg.SetupTokenPath()); err != nil || !strings.Contains(string(b), token) {
		t.Fatalf("setup token not persisted: %q err=%v", string(b), err)
	}
	srv := httptest.NewServer(wz.Handler())
	t.Cleanup(srv.Close)
	return wz, token, srv
}

// TestWizardTokenGate asserts the setup wizard is unreachable without the
// one-time token (Fix 1a): missing/wrong token → 403, correct token → 200.
func TestWizardTokenGate(t *testing.T) {
	_, token, srv := armedWizard(t)

	// No token → 403.
	resp, err := http.Get(srv.URL + "/setup")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("GET /setup without token: status %d, want 403", resp.StatusCode)
	}

	// Wrong token → 403.
	resp, err = http.Get(srv.URL + "/setup?token=deadbeef")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("GET /setup wrong token: status %d, want 403", resp.StatusCode)
	}

	// Correct token → 200 form.
	resp, err = http.Get(srv.URL + "/setup?token=" + token)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /setup correct token: status %d, want 200", resp.StatusCode)
	}

	// POST /setup/test without token → 403.
	resp, err = http.PostForm(srv.URL+"/setup/test", url.Values{"driver": {"sqlite"}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("POST /setup/test without token: status %d, want 403", resp.StatusCode)
	}
}

// TestWizardTokenRemovedOnComplete asserts the token file is deleted after a
// successful create (Fix 1a).
func TestWizardTokenRemovedOnComplete(t *testing.T) {
	wz, token, srv := armedWizard(t)
	resp, err := http.PostForm(srv.URL+"/setup/create", url.Values{
		"driver": {"sqlite"}, "token": {token},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /setup/create: status %d, want 200", resp.StatusCode)
	}
	<-wz.Done()
	if _, err := os.Stat(wz.cfg.SetupTokenPath()); !os.IsNotExist(err) {
		t.Fatalf("setup token file should be removed after completion, stat err=%v", err)
	}
}

// TestWizardSSRFGuard asserts the DSN host guard (Fix 1b): loopback is allowed
// (local DB is the common case), private/link-local/metadata ranges rejected.
func TestWizardSSRFGuard(t *testing.T) {
	blocked := []string{
		"postgres://u:p@169.254.169.254:5432/db", // cloud metadata endpoint
		"postgres://u:p@10.0.0.1:5432/db",        // private 10/8
		"postgres://u:p@192.168.1.10/db",         // private 192.168/16
		"u:p@tcp(172.16.5.4:3306)/db",            // mysql form, private 172.16/12
	}
	for _, dsn := range blocked {
		if err := checkDSNHost(dsn); err == nil {
			t.Errorf("DSN %q should be rejected by the SSRF guard", dsn)
		}
	}

	allowed := []string{
		"",                                 // sqlite / hostless
		"postgres://u:p@127.0.0.1:5432/db", // loopback allowed
		"postgres://u:p@localhost:5432/db", // localhost allowed
		"u:p@tcp(127.0.0.1:3306)/db",       // mysql loopback allowed
	}
	for _, dsn := range allowed {
		if err := checkDSNHost(dsn); err != nil {
			t.Errorf("DSN %q should be allowed, got %v", dsn, err)
		}
	}
}

// TestWizardTestRejectsInternalHost drives the guard through the HTTP handler:
// /setup/test with a metadata-endpoint DSN is rejected before any connection.
func TestWizardTestRejectsInternalHost(t *testing.T) {
	_, token, srv := armedWizard(t)
	resp, err := http.PostForm(srv.URL+"/setup/test", url.Values{
		"driver": {"postgres"}, "dsn": {"postgres://u:p@169.254.169.254:5432/db"}, "token": {token},
	})
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), "rejected") {
		t.Fatalf("expected connection rejection message, got:\n%s", string(body))
	}
}
