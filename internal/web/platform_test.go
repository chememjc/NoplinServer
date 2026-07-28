package web

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"curtisanalytical.com/noplin/internal/audit"
	"curtisanalytical.com/noplin/internal/config"
	"curtisanalytical.com/noplin/internal/db"
	"curtisanalytical.com/noplin/internal/jex"
	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/service"
	"curtisanalytical.com/noplin/internal/settings"
	"curtisanalytical.com/noplin/internal/store"
	"curtisanalytical.com/noplin/internal/store/sqldb"
)

// buildProdEnv builds a handler+server in prod mode with a fixed BaseURL so the
// M6 origin checks can be exercised.
func buildProdEnv(t *testing.T, baseURL string) (*httptest.Server, *http.Client) {
	t.Helper()
	d, err := db.OpenSQLite(filepath.Join(t.TempDir(), "test.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	st := sqldb.New(d)
	t.Cleanup(func() { st.Close() })

	hash, _ := bcrypt.GenerateFromPassword([]byte(userPass), bcrypt.MinCost)
	now := time.Now().UnixMilli()
	u := &model.User{ID: model.NewID(), Email: userEmail, PasswordHash: string(hash),
		Enabled: true, CreatedTime: now, UpdatedTime: now}
	if err := st.WriteTx(context.Background(), func(q store.Q) error {
		return q.CreateUser(context.Background(), u)
	}); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.Env = "prod"
	cfg.BaseURL = baseURL
	auth := service.NewAuth(st, cfg.SessionTTL())
	items := service.NewItems(st, 0)
	shares := service.NewShares(st)
	shares.SetItems(items) // server-side share stamping, as production wires it
	twoFA := newTestTwoFA(t, st)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	handler := New(cfg, st, auth, items, shares, twoFA, nil, settings.NewService(st), audit.New(st, log), log, nil)
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	return srv, client
}

// TestLoginOriginFailClosed asserts M6: in prod, a login POST with neither
// Origin nor Referer is rejected, while a matching Origin is accepted.
func TestLoginOriginFailClosed(t *testing.T) {
	srv, client := buildProdEnv(t, "https://noplin.example")

	form := "email=" + userEmail + "&password=" + userPass

	// No Origin/Referer: fail closed (403).
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/login", strings.NewReader(form))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("headerless prod login must be 403, got %d", resp.StatusCode)
	}

	// Matching Origin: allowed through to credential handling (303 on success).
	req, _ = http.NewRequest(http.MethodPost, srv.URL+"/login", strings.NewReader(form))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "https://noplin.example")
	resp, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusForbidden {
		t.Fatalf("matching-origin login must not be rejected, got %d", resp.StatusCode)
	}

	// Mismatched Origin: rejected.
	req, _ = http.NewRequest(http.MethodPost, srv.URL+"/login", strings.NewReader(form))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "https://evil.example")
	resp, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin login must be 403, got %d", resp.StatusCode)
	}
}

// TestAuditLoginRecorded verifies a successful web login lands in the audit log.
func TestAuditLoginRecorded(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)

	rows, err := e.st.Read().AuditPage(context.Background(),
		store.AuditFilter{Action: audit.LoginSuccess, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) == 0 {
		t.Fatal("expected a login.success audit row")
	}
	if rows[0].ActorEmail != userEmail {
		t.Fatalf("audit actor = %q, want %q", rows[0].ActorEmail, userEmail)
	}
}

// TestWebJEXImportRoundTrip imports a small JEX archive through the web UI and
// verifies the items appear and the action is audited.
func TestWebJEXImportRoundTrip(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()

	// Seed a folder + note, then export the account to a JEX archive.
	folderID := e.createFolder("Research", token)
	e.createNote(folderID, "First note", "hello body", token)

	var archive bytes.Buffer
	if _, err := jex.Export(context.Background(), e.st.Read(), e.userID, &archive); err != nil {
		t.Fatalf("export: %v", err)
	}

	notesBefore := e.countNotes()

	// Build the multipart upload (csrf field + .jex file) and POST /import.
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("csrf", token)
	fw, _ := mw.CreateFormFile("file", "backup.jex")
	fw.Write(archive.Bytes())
	mw.Close()

	req, _ := http.NewRequest(http.MethodPost, e.srv.URL+"/import", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("import status %d:\n%s", resp.StatusCode, page)
	}
	if !strings.Contains(string(page), "Import complete") {
		t.Fatalf("import result page missing summary:\n%s", page)
	}

	if after := e.countNotes(); after <= notesBefore {
		t.Fatalf("import did not add notes: before %d after %d", notesBefore, after)
	}

	// The import is audited.
	rows, _ := e.st.Read().AuditPage(context.Background(),
		store.AuditFilter{Action: audit.JEXImport, Limit: 10})
	if len(rows) == 0 {
		t.Fatal("expected a jex.import audit row")
	}
}

// countNotes counts the user's Joplin note items.
func (e *testEnv) countNotes() int {
	e.t.Helper()
	metas, err := e.st.Read().ItemMetasByJopType(context.Background(), e.userID, model.JopNote)
	if err != nil {
		e.t.Fatal(err)
	}
	return len(metas)
}

// TestWebJEXImportFormShowsLimit checks the upload form states the ceiling.
// Discovering it by uploading past it costs the user the whole upload first.
func TestWebJEXImportFormShowsLimit(t *testing.T) {
	e := newTestEnvWith(t, func(c *config.Config) { c.JEX.MaxImportBytes = 256 << 20 })
	e.login(userEmail, userPass)
	_, page := e.get("/import")
	if !strings.Contains(page, "256 MiB") {
		t.Fatalf("import form should state the 256 MiB limit:\n%s", page)
	}
}

// TestWebJEXImportOverSizeLimit pins the failure a too-large upload produces.
//
// The body cap lives in ServeHTTP (jex.max_import_bytes for /import), but it
// trips inside ParseMultipartForm in authed() — which is generic parse-failure
// territory. Without the MaxBytesError branch there, an oversized but perfectly
// valid .jex is reported as "Malformed form submission", which reads as a
// corrupt archive and hides the one number the operator has to change.
func TestWebJEXImportOverSizeLimit(t *testing.T) {
	const limit = 64 << 10
	e := newTestEnvWith(t, func(c *config.Config) { c.JEX.MaxImportBytes = limit })
	e.login(userEmail, userPass)
	token := e.csrf()

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("csrf", token)
	fw, _ := mw.CreateFormFile("file", "backup.jex")
	fw.Write(bytes.Repeat([]byte("x"), limit*2))
	mw.Close()

	req, _ := http.NewRequest(http.MethodPost, e.srv.URL+"/import", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized import status = %d, want 413:\n%s", resp.StatusCode, page)
	}
	if strings.Contains(string(page), "Malformed form submission") {
		t.Fatal("oversized upload must not be reported as a malformed form")
	}
	if !strings.Contains(string(page), strconv.Itoa(limit)) {
		t.Fatalf("error page should name the %d-byte limit:\n%s", limit, page)
	}
}

// TestAdminDatabaseMigrateButtonState: with every migration applied the
// database page renders the migrate button disabled with a no-pending note;
// once a migration is made pending it renders enabled with the count.
func TestAdminDatabaseMigrateButtonState(t *testing.T) {
	e := newTestEnv(t)
	e.login(adminEmail, adminPass)

	_, body := e.get("/admin/database")
	if !strings.Contains(body, `<button type="submit" disabled>Run pending migrations</button>`) {
		t.Fatalf("fresh env: migrate button should render disabled:\n%s", body)
	}
	if !strings.Contains(body, "No pending migrations") {
		t.Fatal("fresh env: missing the no-pending note")
	}

	// Simulate a pending migration cheaply by forgetting the newest applied
	// version. The schema itself is untouched, so the page still renders.
	if _, err := e.db.Writer.ExecContext(context.Background(),
		`DELETE FROM schema_migrations WHERE version = (SELECT MAX(version) FROM schema_migrations)`); err != nil {
		t.Fatal(err)
	}

	_, body = e.get("/admin/database")
	if !strings.Contains(body, "Run pending migrations (1)") {
		t.Fatalf("pending env: expected enabled button with count:\n%s", body)
	}
	if strings.Contains(body, `disabled>Run pending migrations`) {
		t.Fatal("pending env: button must not be disabled")
	}
}

// TestAdminDatabaseMigrateNoop: POSTing the migrate form when nothing is
// pending is a no-op — a friendly flash, no db.migration audit record.
func TestAdminDatabaseMigrateNoop(t *testing.T) {
	e := newTestEnv(t)
	e.login(adminEmail, adminPass)

	resp := e.postForm("/admin/database/migrate", url.Values{"csrf": {e.csrf()}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("no-op migrate status = %d, want 303", resp.StatusCode)
	}

	rows, err := e.st.Read().AuditPage(context.Background(),
		store.AuditFilter{Action: audit.MigrationRun, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 {
		t.Fatalf("no-op migrate must not record an audit row, got %d", len(rows))
	}

	_, body := e.get("/admin/database")
	if !strings.Contains(body, "No pending migrations.") {
		t.Fatal("expected the no-pending flash on the next page load")
	}
}
