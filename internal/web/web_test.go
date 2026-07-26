package web

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"curtisanalytical.com/noplin/internal/audit"
	"curtisanalytical.com/noplin/internal/config"
	"curtisanalytical.com/noplin/internal/db"
	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/serial"
	"curtisanalytical.com/noplin/internal/service"
	"curtisanalytical.com/noplin/internal/settings"
	"curtisanalytical.com/noplin/internal/store"
	"curtisanalytical.com/noplin/internal/store/sqldb"
	"curtisanalytical.com/noplin/internal/twofa"
)

// newTestTwoFA builds a 2FA service with a fixed test key.
func newTestTwoFA(t *testing.T, st store.Store) *service.TwoFA {
	t.Helper()
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	mgr, err := twofa.NewManager(key)
	if err != nil {
		t.Fatal(err)
	}
	return service.NewTwoFA(st, mgr, "NoplinTest")
}

const (
	userEmail  = "user@test.local"
	userPass   = "hunter22!"
	adminEmail = "admin@test.local"
	adminPass  = "s3cret-admin"
)

type testEnv struct {
	t       *testing.T
	srv     *httptest.Server
	st      store.Store
	items   *service.Items
	shares  *service.Shares
	client  *http.Client
	userID  string
	user    *model.User
	handler *Handler
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	return newTestEnvWith(t, nil)
}

// newTestEnvWith builds a test env, letting the caller adjust the config
// before the handler is constructed.
func newTestEnvWith(t *testing.T, tweak func(*config.Config)) *testEnv {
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

	mkUser := func(email, pass string, admin bool) *model.User {
		hash, _ := bcrypt.GenerateFromPassword([]byte(pass), bcrypt.MinCost)
		now := time.Now().UnixMilli()
		u := &model.User{ID: model.NewID(), Email: email, PasswordHash: string(hash),
			IsAdmin: admin, Enabled: true, CreatedTime: now, UpdatedTime: now}
		if err := st.WriteTx(context.Background(), func(q store.Q) error {
			return q.CreateUser(context.Background(), u)
		}); err != nil {
			t.Fatal(err)
		}
		return u
	}
	user := mkUser(userEmail, userPass, false)
	mkUser(adminEmail, adminPass, true)

	cfg := config.Default()
	// Dev env: the test harness posts without Origin/Referer headers, which the
	// M6 fail-closed rule permits only in dev.
	cfg.Env = "dev"
	if tweak != nil {
		tweak(&cfg)
	}
	auth := service.NewAuth(st, cfg.SessionTTL())
	items := service.NewItems(st, 0)
	shares := service.NewShares(st)
	twoFA := newTestTwoFA(t, st)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	set := settings.NewService(st)
	aud := audit.New(st, log)
	backup := func(ctx context.Context) (string, error) { return "/backups/test.sqlite.gz", nil }
	handler := New(cfg, st, auth, items, shares, twoFA, nil, set, aud, log, backup)
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	jar, _ := cookiejar.New(nil)
	client := &http.Client{
		Jar: jar,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse // never follow, so we can assert on 3xx + Location
		},
	}
	return &testEnv{t: t, srv: srv, st: st, items: items, shares: shares, client: client, userID: user.ID, user: user, handler: handler.(*Handler)}
}

func (e *testEnv) get(path string) (*http.Response, string) {
	e.t.Helper()
	resp, err := e.client.Get(e.srv.URL + path)
	if err != nil {
		e.t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, string(b)
}

func (e *testEnv) postForm(path string, form url.Values) *http.Response {
	e.t.Helper()
	resp, err := e.client.PostForm(e.srv.URL+path, form)
	if err != nil {
		e.t.Fatal(err)
	}
	resp.Body.Close()
	return resp
}

// freshClient returns a client with its own cookie jar, for tests that need
// several independent "browsers" against the same server.
func (e *testEnv) freshClient() *http.Client {
	jar, _ := cookiejar.New(nil)
	return &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
}

// postFormFrom posts as a given client claiming a given client IP. The test
// server trusts the loopback peer, so X-Forwarded-For is honored.
func (e *testEnv) postFormFrom(c *http.Client, path, clientIP string, form url.Values) *http.Response {
	e.t.Helper()
	req, err := http.NewRequest(http.MethodPost, e.srv.URL+path, strings.NewReader(form.Encode()))
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-Forwarded-For", clientIP)
	resp, err := c.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	resp.Body.Close()
	return resp
}

// postFormAs is postForm against a caller-supplied client.
func (e *testEnv) postFormAs(c *http.Client, path string, form url.Values) *http.Response {
	e.t.Helper()
	resp, err := c.PostForm(e.srv.URL+path, form)
	if err != nil {
		e.t.Fatal(err)
	}
	resp.Body.Close()
	return resp
}

func (e *testEnv) login(email, pass string) {
	e.t.Helper()
	resp := e.postForm("/login", url.Values{"email": {email}, "password": {pass}})
	if resp.StatusCode != http.StatusSeeOther {
		e.t.Fatalf("login %s: status %d", email, resp.StatusCode)
	}
}

var csrfRe = regexp.MustCompile(`name="csrf" value="([0-9a-f]+)"`)

// csrf pulls the session CSRF token out of a rendered page.
func (e *testEnv) csrf() string {
	e.t.Helper()
	_, body := e.get("/notebooks")
	m := csrfRe.FindStringSubmatch(body)
	if m == nil {
		e.t.Fatalf("no csrf token in /notebooks page")
	}
	return m[1]
}

// createFolder posts a new notebook and returns its jop id.
func (e *testEnv) createFolder(title, csrf string) string {
	e.t.Helper()
	resp := e.postForm("/notebooks", url.Values{"title": {title}, "csrf": {csrf}})
	if resp.StatusCode != http.StatusSeeOther {
		e.t.Fatalf("create folder: status %d", resp.StatusCode)
	}
	loc := resp.Header.Get("Location")
	return strings.TrimPrefix(loc, "/notebooks?folder=")
}

func TestLoginFlow(t *testing.T) {
	e := newTestEnv(t)

	// Logged-out access to an app page redirects to /login.
	resp, _ := e.get("/notebooks")
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/login" {
		t.Fatalf("logged-out /notebooks: status %d loc %q", resp.StatusCode, resp.Header.Get("Location"))
	}

	// Wrong password: 401, no session cookie.
	resp = e.postForm("/login", url.Values{"email": {userEmail}, "password": {"nope"}})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad login status %d", resp.StatusCode)
	}
	for _, c := range resp.Cookies() {
		if c.Name == sessionCookie && c.Value != "" {
			t.Fatal("bad login must not set a session cookie")
		}
	}

	// Correct password: redirect + session cookie set.
	resp = e.postForm("/login", url.Values{"email": {userEmail}, "password": {userPass}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("good login status %d", resp.StatusCode)
	}
	var found bool
	for _, c := range resp.Cookies() {
		if c.Name == sessionCookie && c.Value != "" {
			found = true
		}
	}
	if !found {
		t.Fatal("good login must set a session cookie")
	}

	// Now the app page is reachable.
	resp, _ = e.get("/notebooks")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("authenticated /notebooks status %d", resp.StatusCode)
	}
}

func TestCSRFRequired(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)

	// No token: rejected.
	resp := e.postForm("/notebooks", url.Values{"title": {"NB"}})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("POST without csrf must be 403, got %d", resp.StatusCode)
	}

	// With token: accepted.
	resp = e.postForm("/notebooks", url.Values{"title": {"NB"}, "csrf": {e.csrf()}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST with csrf must succeed, got %d", resp.StatusCode)
	}
}

func TestCreateNotebookAndNote(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()

	folderID := e.createFolder("Work", token)
	if len(folderID) != 32 {
		t.Fatalf("bad folder id %q", folderID)
	}

	resp := e.postForm("/notes", url.Values{
		"folder": {folderID}, "title": {"First"}, "body": {"# Hello\n\nWorld"}, "csrf": {token},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("create note status %d", resp.StatusCode)
	}
	noteID := strings.TrimPrefix(resp.Header.Get("Location"), "/notes/")
	if len(noteID) != 32 {
		t.Fatalf("bad note id %q", noteID)
	}

	// Item exists in the store under <id>.md.
	it, err := e.st.Read().ItemByName(context.Background(), e.userID, noteID+".md")
	if err != nil || it == nil {
		t.Fatalf("note item missing: %v", err)
	}
	if _, err := serial.ExtractFields(it.Content); err != nil {
		t.Fatalf("stored note does not parse: %v", err)
	}

	// A create change row was recorded for both the folder and the note.
	changes, err := e.st.Read().ChangesAfter(context.Background(), e.userID, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	seenNote := false
	for _, c := range changes {
		if c.ItemName == noteID+".md" && c.Type == model.ChangeCreate {
			seenNote = true
		}
	}
	if !seenNote {
		t.Fatalf("no create change row for the note: %+v", changes)
	}

	// Prop order of the created note matches the fixture key order exactly.
	fixture, err := os.ReadFile(filepath.Join("..", "..", "testdata", "serialized", "note_full.md"))
	if err != nil {
		t.Fatal(err)
	}
	wantKeys := propKeys(t, fixture)
	gotKeys := propKeys(t, it.Content)
	if strings.Join(wantKeys, ",") != strings.Join(gotKeys, ",") {
		t.Fatalf("prop order mismatch:\nwant %v\ngot  %v", wantKeys, gotKeys)
	}
}

func propKeys(t *testing.T, content []byte) []string {
	t.Helper()
	doc, err := serial.ParseDoc(content)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	keys := make([]string, len(doc.Props.List))
	for i, p := range doc.Props.List {
		keys[i] = p.Key
	}
	return keys
}

func TestEditPreservesUnknownProps(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("NB", token)

	// Seed a note carrying a future/unknown prop, saved via the same write path.
	noteID := model.NewID()
	doc := buildNoteDoc(noteID, folderID, "Orig", "orig body", time.Now().UnixMilli())
	doc.SetProp("future_field", "keepme")
	u, _ := e.st.Read().UserByID(context.Background(), e.userID)
	if _, err := e.items.Save(context.Background(), u, noteID+".md", doc.Bytes(), ""); err != nil {
		t.Fatal(err)
	}
	before, _ := e.st.Read().ItemByName(context.Background(), e.userID, noteID+".md")
	origDoc, _ := serial.ParseDoc(before.Content)
	origUpdated, _ := origDoc.GetProp("updated_time")

	time.Sleep(2 * time.Millisecond)
	resp := e.postForm("/notes/"+noteID, url.Values{
		"title": {"Edited"}, "body": {"new body"}, "csrf": {token},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("edit status %d", resp.StatusCode)
	}

	after, _ := e.st.Read().ItemByName(context.Background(), e.userID, noteID+".md")
	adoc, err := serial.ParseDoc(after.Content)
	if err != nil {
		t.Fatal(err)
	}
	if adoc.Title != "Edited" || adoc.Body != "new body" {
		t.Fatalf("edit not applied: title=%q body=%q", adoc.Title, adoc.Body)
	}
	if v, ok := adoc.GetProp("future_field"); !ok || v != "keepme" {
		t.Fatalf("unknown prop not preserved: %q %v", v, ok)
	}
	if nu, _ := adoc.GetProp("updated_time"); nu == origUpdated {
		t.Fatalf("updated_time not bumped (%q)", nu)
	}

	// An update change row was recorded.
	changes, _ := e.st.Read().ChangesAfter(context.Background(), e.userID, 0, 100)
	sawUpdate := false
	for _, c := range changes {
		if c.ItemName == noteID+".md" && c.Type == model.ChangeUpdate {
			sawUpdate = true
		}
	}
	if !sawUpdate {
		t.Fatalf("no update change row recorded: %+v", changes)
	}
}

func TestEncryptedNoteRejected(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()

	noteID := model.NewID()
	content := []byte("id: " + noteID + "\n" +
		"parent_id: \n" +
		"encryption_applied: 1\n" +
		"type_: 1")
	u, _ := e.st.Read().UserByID(context.Background(), e.userID)
	if _, err := e.items.Save(context.Background(), u, noteID+".md", content, ""); err != nil {
		t.Fatal(err)
	}

	// Edit form is refused.
	resp, _ := e.get("/notes/" + noteID + "/edit")
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("encrypted edit form status %d", resp.StatusCode)
	}
	// Save is refused.
	resp = e.postForm("/notes/"+noteID, url.Values{"title": {"x"}, "body": {"y"}, "csrf": {token}})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("encrypted save status %d", resp.StatusCode)
	}
}

func TestAdminAccessControl(t *testing.T) {
	e := newTestEnv(t)

	// Non-admin is forbidden.
	e.login(userEmail, userPass)
	resp, _ := e.get("/admin/users")
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("non-admin /admin/users status %d", resp.StatusCode)
	}

	// Admin can list and create users.
	e.login(adminEmail, adminPass)
	resp, _ = e.get("/admin/users")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("admin /admin/users status %d", resp.StatusCode)
	}
	token := e.csrf()
	// Below the minimum: rejected, and no account is created.
	resp = e.postForm("/admin/users", url.Values{
		"email": {"short@test.local"}, "password": {"pw12345"}, "admin": {"1"}, "csrf": {token},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("short-password create status %d", resp.StatusCode)
	}
	if u, _ := e.st.Read().UserByEmail(context.Background(), "short@test.local"); u != nil {
		t.Fatal("a password below MinPasswordLen created an account")
	}

	resp = e.postForm("/admin/users", url.Values{
		"email": {"new@test.local"}, "password": {"pw123456"}, "admin": {"1"}, "csrf": {token},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("create user status %d", resp.StatusCode)
	}
	created, err := e.st.Read().UserByEmail(context.Background(), "new@test.local")
	if err != nil || created == nil {
		t.Fatalf("user not created: %v", err)
	}
	if !created.IsAdmin {
		t.Fatal("admin checkbox not honored")
	}
	if bcrypt.CompareHashAndPassword([]byte(created.PasswordHash), []byte("pw123456")) != nil {
		t.Fatal("stored password hash does not verify")
	}
}

// TestAdminPasswordResetRevokesSessions pins the break-glass behaviour: an
// admin resetting a compromised account's password must invalidate the
// attacker's existing session immediately, not leave it live for the rest of
// its TTL.
func TestAdminPasswordResetRevokesSessions(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()

	// Stand in for the attacker: a valid session on the victim's account.
	auth := service.NewAuth(e.st, config.Default().SessionTTL())
	victimSess, err := auth.CreateSession(ctx, e.user, model.SessionWeb)
	if err != nil {
		t.Fatal(err)
	}
	if got, _, _ := auth.SessionUser(ctx, victimSess.ID, model.SessionWeb); got == nil {
		t.Fatal("precondition: session should be valid")
	}

	e.login(adminEmail, adminPass)
	token := e.csrf()
	resp := e.postForm("/admin/users/"+e.userID+"/password", url.Values{
		"csrf": {token}, "password": {"a-brand-new-password"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("admin password reset status %d", resp.StatusCode)
	}

	if got, _, _ := auth.SessionUser(ctx, victimSess.ID, model.SessionWeb); got != nil {
		t.Fatal("session survived an admin password reset")
	}
}

// TestFailedLoginsDoNotLockOutTheRealUser pins the property the per-account
// throttle is supposed to have: an attacker who knows a victim's email must
// not be able to lock them out of their own account by burning the account's
// failure budget. The account bucket therefore gates only the failure path —
// a correct password always works.
func TestFailedLoginsDoNotLockOutTheRealUser(t *testing.T) {
	// Trust the loopback peer so each request can present its own client
	// address: otherwise every request shares one per-IP bucket and that,
	// not the per-account bucket, would be what refuses the victim.
	e := newTestEnvWith(t, func(c *config.Config) {
		c.Security.TrustedProxies = []string{"127.0.0.1/32", "::1/128"}
	})
	limit := config.Default().Security.LoginMaxAttempts

	// Attacker: exhaust the victim's per-account budget with wrong passwords,
	// each from a different source address (a botnet, or one IPv6 /64).
	for i := 0; i < limit+5; i++ {
		resp := e.postFormFrom(e.freshClient(), "/login", fmt.Sprintf("203.0.113.%d", i%250+1),
			url.Values{"email": {userEmail}, "password": {"definitely-not-the-password"}})
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("attempt %d: status %d, want 401", i, resp.StatusCode)
		}
	}

	// Victim, from their own address, with the correct password: must get in.
	resp := e.postFormFrom(e.freshClient(), "/login", "198.51.100.7",
		url.Values{"email": {userEmail}, "password": {userPass}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("correct password after %d failed attempts: status %d, want 303 — "+
			"the account bucket is locking the real user out", limit+5, resp.StatusCode)
	}
	if resp.Header.Get("Location") != "/notebooks" {
		t.Fatalf("login redirect = %q, want /notebooks", resp.Header.Get("Location"))
	}
}
