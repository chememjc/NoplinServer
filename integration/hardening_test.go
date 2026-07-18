//go:build integration

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"curtisanalytical.com/noplin/internal/db"
)

// startWithUser boots a server, creates a user, and returns a configured
// client for it.
func startWithUser(t *testing.T, email string) (*Harness, *JoplinCLI) {
	t.Helper()
	h := &Harness{}
	h.StartServer(t)
	h.CreateUser(t, email, "integration-pass-1", false)
	c := NewClient(t, h.BaseURL, email, "integration-pass-1")
	c.Configure(t)
	return h, c
}

func mustRun(t *testing.T, c *JoplinCLI, args ...string) string {
	t.Helper()
	out, err := c.Run(args...)
	if err != nil {
		t.Fatalf("joplin %v: %v\n%s", args, err, out)
	}
	return out
}

func mustSync(t *testing.T, c *JoplinCLI, label string) string {
	t.Helper()
	out, err := c.Sync()
	if err != nil {
		t.Fatalf("sync (%s): %v\n%s", label, err, out)
	}
	return out
}

// openServerDB opens the running server's SQLite database read-side (safe
// under WAL) for direct assertions about stored state.
func openServerDB(t *testing.T, h *Harness) *db.DB {
	t.Helper()
	d, err := db.OpenSQLite(filepath.Join(h.DataDir, "noplin.sqlite"))
	if err != nil {
		t.Fatalf("open server db: %v", err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

// apiSession logs into the server over raw HTTP and returns the session id.
func apiSession(t *testing.T, h *Harness, email, password string) string {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"email": email, "password": password})
	resp, err := http.Post(h.BaseURL+"/api/sessions", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || out.ID == "" {
		t.Fatalf("session create failed: %v %v", resp.Status, err)
	}
	return out.ID
}

func apiCall(t *testing.T, h *Harness, session, method, path string, payload any) (int, []byte) {
	t.Helper()
	var body []byte
	if payload != nil {
		body, _ = json.Marshal(payload)
	}
	req, _ := http.NewRequest(method, h.BaseURL+path, bytes.NewReader(body))
	req.Header.Set("X-API-AUTH", session)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw := new(bytes.Buffer)
	raw.ReadFrom(resp.Body)
	return resp.StatusCode, raw.Bytes()
}

// TestTwoClientConvergence: edits made on one client propagate to the other
// through the server; both clients converge.
func TestTwoClientConvergence(t *testing.T) {
	h, c1 := startWithUser(t, "converge@test.local")

	mustRun(t, c1, "mkbook", "SharedBook")
	mustRun(t, c1, "use", "SharedBook")
	mustRun(t, c1, "mknote", "Converge Note")
	mustRun(t, c1, "set", "Converge Note", "body", "original body from c1")
	mustSync(t, c1, "c1 initial")

	c2 := NewClient(t, h.BaseURL, "converge@test.local", "integration-pass-1")
	c2.Configure(t)
	mustSync(t, c2, "c2 initial")

	mustRun(t, c2, "use", "SharedBook")
	if out := mustRun(t, c2, "cat", "Converge Note"); !strings.Contains(out, "original body from c1") {
		t.Fatalf("c2 did not receive the note body:\n%s", out)
	}

	// c2 edits and pushes; c1 pulls.
	mustRun(t, c2, "set", "Converge Note", "body", "edited on c2")
	mustSync(t, c2, "c2 push edit")
	mustSync(t, c1, "c1 pull edit")
	mustRun(t, c1, "use", "SharedBook")
	if out := mustRun(t, c1, "cat", "Converge Note"); !strings.Contains(out, "edited on c2") {
		t.Fatalf("c1 did not converge to c2's edit:\n%s", out)
	}
}

// TestDeletePropagation: a delete on one client removes the note on the
// other after sync.
func TestDeletePropagation(t *testing.T) {
	h, c1 := startWithUser(t, "delete@test.local")

	mustRun(t, c1, "mkbook", "DelBook")
	mustRun(t, c1, "use", "DelBook")
	mustRun(t, c1, "mknote", "Doomed Note")
	mustRun(t, c1, "mknote", "Survivor Note")
	mustSync(t, c1, "c1 initial")

	c2 := NewClient(t, h.BaseURL, "delete@test.local", "integration-pass-1")
	c2.Configure(t)
	mustSync(t, c2, "c2 initial")

	mustRun(t, c2, "use", "DelBook")
	mustRun(t, c2, "rmnote", "Doomed Note", "-f")
	mustSync(t, c2, "c2 push delete")

	mustSync(t, c1, "c1 pull delete")
	mustRun(t, c1, "use", "DelBook")
	out := mustRun(t, c1, "ls")
	if strings.Contains(out, "Doomed Note") {
		t.Fatalf("deleted note still present on c1:\n%s", out)
	}
	if !strings.Contains(out, "Survivor Note") {
		t.Fatalf("unrelated note vanished on c1:\n%s", out)
	}
}

// TestResourceSync: an attached file uploads as a .resource blob and reaches
// a second client intact.
func TestResourceSync(t *testing.T) {
	h, c1 := startWithUser(t, "resource@test.local")

	// A distinctive binary payload (not valid UTF-8, includes NUL).
	payload := append([]byte("NOPLIN-BINARY\x00\xff\xfe"), bytes.Repeat([]byte{0xAB}, 4096)...)
	attachment := filepath.Join(t.TempDir(), "blob.bin")
	if err := os.WriteFile(attachment, payload, 0o600); err != nil {
		t.Fatal(err)
	}

	mustRun(t, c1, "mkbook", "ResBook")
	mustRun(t, c1, "use", "ResBook")
	mustRun(t, c1, "mknote", "Res Note")
	mustRun(t, c1, "attach", "Res Note", attachment)
	mustSync(t, c1, "c1 push resource")

	// Server-side: exactly one .resource blob, byte-identical to the file.
	d := openServerDB(t, h)
	var count int
	var content []byte
	err := d.Reader.QueryRowContext(context.Background(),
		`SELECT count(*) FROM items WHERE name LIKE '.resource/%'`).Scan(&count)
	if err != nil || count != 1 {
		t.Fatalf("expected 1 resource blob on server, got %d (%v)", count, err)
	}
	err = d.Reader.QueryRowContext(context.Background(),
		`SELECT content FROM items WHERE name LIKE '.resource/%'`).Scan(&content)
	if err != nil || !bytes.Equal(content, payload) {
		t.Fatalf("resource blob not byte-identical on server (%d vs %d bytes, err=%v)",
			len(content), len(payload), err)
	}

	// Second client pulls the note+resource without error.
	c2 := NewClient(t, h.BaseURL, "resource@test.local", "integration-pass-1")
	c2.Configure(t)
	mustSync(t, c2, "c2 pull resource")
	mustRun(t, c2, "use", "ResBook")
	if out := mustRun(t, c2, "ls"); !strings.Contains(out, "Res Note") {
		t.Fatalf("note with resource missing on c2:\n%s", out)
	}
}

// TestForcedResync: when the server has pruned the change row a client's
// cursor points at, the client must transparently full-resync.
func TestForcedResync(t *testing.T) {
	h, c1 := startWithUser(t, "resync@test.local")

	mustRun(t, c1, "mkbook", "ResyncBook")
	mustRun(t, c1, "use", "ResyncBook")
	mustRun(t, c1, "mknote", "Before Note")
	mustSync(t, c1, "c1 initial")

	c2 := NewClient(t, h.BaseURL, "resync@test.local", "integration-pass-1")
	c2.Configure(t)
	mustSync(t, c2, "c2 initial") // c2 now holds a delta cursor

	// Simulate aggressive retention: drop ALL change history server-side.
	d := openServerDB(t, h)
	if _, err := d.Writer.ExecContext(context.Background(), `DELETE FROM changes`); err != nil {
		t.Fatalf("wipe changes: %v", err)
	}

	// New content appears after the wipe.
	mustRun(t, c1, "mknote", "After Note")
	mustSync(t, c1, "c1 push after wipe")

	// c2's cursor is now unknown -> server answers resyncRequired -> the
	// client must recover on its own and still see the new note.
	out := mustSync(t, c2, "c2 resync")
	mustRun(t, c2, "use", "ResyncBook")
	ls := mustRun(t, c2, "ls")
	if !strings.Contains(ls, "After Note") {
		t.Fatalf("c2 did not recover from pruned cursor.\nsync output:\n%s\nls:\n%s", out, ls)
	}
}

// TestLockAPIWithModernClient documents two verified facts:
//
//  1. Joplin clients since at least 3.6.x have the sync-lock mechanism
//     hard-disabled upstream (LockHandler.acquireLock returns a null lock
//     unconditionally), so a foreign exclusive lock must NOT block a modern
//     client's sync.
//  2. The lock API itself still enforces the protocol over the wire for
//     older clients that do use it (409 + exact conflict codes).
func TestLockAPIWithModernClient(t *testing.T) {
	h, c1 := startWithUser(t, "locks@test.local")

	mustRun(t, c1, "mkbook", "LockBook")
	mustRun(t, c1, "use", "LockBook")
	mustRun(t, c1, "mknote", "Lock Note")
	mustSync(t, c1, "c1 initial")

	session := apiSession(t, h, "locks@test.local", "integration-pass-1")
	status, body := apiCall(t, h, session, "POST", "/api/locks",
		map[string]any{"type": 2, "clientType": 1, "clientId": "blocker-client"})
	if status != 200 {
		t.Fatalf("acquire exclusive lock: %d %s", status, body)
	}

	// Fact 1: the 3.6.x client ignores locks entirely; its sync succeeds.
	mustRun(t, c1, "mknote", "Unblocked Note")
	mustSync(t, c1, "c1 while exclusive lock held (modern clients ignore locks)")

	// Fact 2: the wire protocol still arbitrates locks for older clients.
	status, body = apiCall(t, h, session, "POST", "/api/locks",
		map[string]any{"type": 1, "clientType": 3, "clientId": "old-client"})
	if status != 409 || !strings.Contains(string(body), `"hasExclusiveLock"`) {
		t.Fatalf("sync lock vs exclusive must be 409/hasExclusiveLock over the wire: %d %s", status, body)
	}
	if status, body = apiCall(t, h, session, "DELETE", "/api/locks/2_1_blocker-client", nil); status != 200 {
		t.Fatalf("release lock: %d %s", status, body)
	}
	if status, _ = apiCall(t, h, session, "POST", "/api/locks",
		map[string]any{"type": 1, "clientType": 3, "clientId": "old-client"}); status != 200 {
		t.Fatalf("sync lock after release must succeed: %d", status)
	}
}

// TestE2EEPassthrough: with client-side encryption enabled the server must
// store opaque ciphertext (flagged via the plaintext props tail) and serve
// it back to other clients unchanged.
func TestE2EEPassthrough(t *testing.T) {
	h, c1 := startWithUser(t, "e2ee@test.local")

	// The CLI's `e2ee enable` silently no-ops unless the master password
	// setting is populated first (verified against joplin 3.6.2).
	mustRun(t, c1, "config", "encryption.masterPassword", "secret-e2ee-pw")
	mustRun(t, c1, "e2ee", "enable", "--password", "secret-e2ee-pw")
	if out := mustRun(t, c1, "e2ee", "status"); !strings.Contains(out, "Enabled") {
		t.Fatalf("e2ee did not enable:\n%s", out)
	}

	mustRun(t, c1, "mkbook", "SecretBook")
	mustRun(t, c1, "use", "SecretBook")
	mustRun(t, c1, "mknote", "Secret Note")
	mustRun(t, c1, "set", "Secret Note", "body", "TOP-SECRET-PLAINTEXT-MARKER")
	mustSync(t, c1, "c1 encrypted push")

	d := openServerDB(t, h)
	ctx := context.Background()

	// Note items must be flagged encrypted and must not leak plaintext.
	var encCount, noteCount int
	if err := d.Reader.QueryRowContext(ctx,
		`SELECT count(*) FROM items WHERE jop_type = 1`).Scan(&noteCount); err != nil || noteCount == 0 {
		t.Fatalf("no notes on server (err=%v)", err)
	}
	if err := d.Reader.QueryRowContext(ctx,
		`SELECT count(*) FROM items WHERE jop_type = 1 AND jop_encryption_applied = 1`).Scan(&encCount); err != nil {
		t.Fatal(err)
	}
	if encCount != noteCount {
		t.Fatalf("%d/%d notes stored without encryption flag", noteCount-encCount, noteCount)
	}
	var leaks int
	if err := d.Reader.QueryRowContext(ctx,
		`SELECT count(*) FROM items WHERE content LIKE '%TOP-SECRET-PLAINTEXT-MARKER%'`).Scan(&leaks); err != nil {
		t.Fatal(err)
	}
	if leaks != 0 {
		t.Fatal("plaintext leaked into stored ciphertext items")
	}

	// A second client can pull the encrypted items without error (they stay
	// encrypted until the user enters the master password there).
	c2 := NewClient(t, h.BaseURL, "e2ee@test.local", "integration-pass-1")
	c2.Configure(t)
	mustSync(t, c2, "c2 encrypted pull")

	fmt.Println("e2ee passthrough verified")
}
