//go:build integration

package integration

import (
	"context"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// webClient wraps a cookie-jar HTTP client logged into the web UI.
type webClient struct {
	http *http.Client
	base string
}

func newWebClient(t *testing.T, h *Harness, email, password string) *webClient {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	c := &webClient{
		http: &http.Client{Jar: jar, Timeout: 15 * time.Second},
		base: h.BaseURL,
	}
	resp, err := c.http.PostForm(h.BaseURL+"/login",
		url.Values{"email": {email}, "password": {password}})
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	// Successful login redirects to /notebooks (the client followed it).
	if !strings.Contains(resp.Request.URL.Path, "/notebooks") {
		t.Fatalf("web login did not land on /notebooks: %s\n%s", resp.Request.URL, body)
	}
	return c
}

func (c *webClient) get(t *testing.T, path string) string {
	t.Helper()
	resp, err := c.http.Get(c.base + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		t.Fatalf("GET %s: %d\n%s", path, resp.StatusCode, body)
	}
	return string(body)
}

func (c *webClient) postForm(t *testing.T, path string, vals url.Values) *http.Response {
	t.Helper()
	resp, err := c.http.PostForm(c.base+path, vals)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp
}

var csrfRe = regexp.MustCompile(`name="csrf" value="([0-9a-f]+)"`)

func extractCSRF(t *testing.T, html string) string {
	t.Helper()
	m := csrfRe.FindStringSubmatch(html)
	if m == nil {
		t.Fatalf("no CSRF token in page:\n%.500s", html)
	}
	return m[1]
}

// TestWebEditSyncsToClient: an edit made in the web UI must reach a real
// Joplin client through normal sync — the web UI is "just another client".
func TestWebEditSyncsToClient(t *testing.T) {
	h, c1 := startWithUser(t, "web@test.local")

	mustRun(t, c1, "mkbook", "WebBook")
	mustRun(t, c1, "use", "WebBook")
	mustRun(t, c1, "mknote", "Web Note")
	mustRun(t, c1, "set", "Web Note", "body", "body before web edit")
	mustSync(t, c1, "c1 initial")

	// Find the note's jop id server-side.
	d := openServerDB(t, h)
	var jopID string
	if err := d.Reader.QueryRowContext(context.Background(),
		`SELECT jop_id FROM items WHERE jop_type = 1`).Scan(&jopID); err != nil {
		t.Fatalf("find note jop_id: %v", err)
	}

	// Log into the web UI, open the editor, save an edit.
	w := newWebClient(t, h, "web@test.local", "integration-pass-1")
	editPage := w.get(t, "/notes/"+jopID+"/edit")
	csrf := extractCSRF(t, editPage)
	if !strings.Contains(editPage, "body before web edit") {
		t.Fatalf("edit page missing current body:\n%.500s", editPage)
	}
	resp := w.postForm(t, "/notes/"+jopID, url.Values{
		"csrf":  {csrf},
		"title": {"Web Note"},
		"body":  {"body EDITED VIA WEB UI"},
	})
	if resp.StatusCode != 200 && resp.StatusCode != 303 {
		t.Fatalf("web save status %d", resp.StatusCode)
	}

	// The real client must pick the edit up via plain sync.
	mustSync(t, c1, "c1 pull web edit")
	mustRun(t, c1, "use", "WebBook")
	if out := mustRun(t, c1, "cat", "Web Note"); !strings.Contains(out, "body EDITED VIA WEB UI") {
		t.Fatalf("client did not receive web edit:\n%s", out)
	}

	// And a note created in the web UI must appear on the client too.
	notebooks := w.get(t, "/notebooks")
	csrf = extractCSRF(t, notebooks)
	var folderID string
	if err := d.Reader.QueryRowContext(context.Background(),
		`SELECT jop_id FROM items WHERE jop_type = 2`).Scan(&folderID); err != nil {
		t.Fatal(err)
	}
	resp = w.postForm(t, "/notes", url.Values{
		"csrf":   {csrf},
		"title":  {"Born In The Web"},
		"body":   {"created without any Joplin app"},
		"folder": {folderID},
	})
	if resp.StatusCode != 200 && resp.StatusCode != 303 {
		t.Fatalf("web create status %d", resp.StatusCode)
	}
	mustSync(t, c1, "c1 pull web-created note")
	if out := mustRun(t, c1, "ls"); !strings.Contains(out, "Born In The Web") {
		t.Fatalf("web-created note missing on client:\n%s", out)
	}
}

// TestJEXRoundTrip: noplin's JEX export must be importable both by noplin
// itself (into another account) and by the official joplin CLI.
func TestJEXRoundTrip(t *testing.T) {
	h, c1 := startWithUser(t, "jex1@test.local")

	payload := []byte("JEX-RESOURCE-PAYLOAD-\x01\x02\x03")
	attachment := filepath.Join(t.TempDir(), "data.bin")
	if err := os.WriteFile(attachment, payload, 0o600); err != nil {
		t.Fatal(err)
	}

	mustRun(t, c1, "mkbook", "JexBook")
	mustRun(t, c1, "use", "JexBook")
	mustRun(t, c1, "mknote", "Jex Note One")
	mustRun(t, c1, "set", "Jex Note One", "body", "first note body")
	mustRun(t, c1, "mknote", "Jex Note Two")
	mustRun(t, c1, "attach", "Jex Note Two", attachment)
	mustSync(t, c1, "c1 seed")

	// Export account 1 with the noplin CLI.
	jexPath := filepath.Join(t.TempDir(), "export.jex")
	out, err := exec.Command(h.BinPath, "export", "--config", h.ConfigPath,
		"--email", "jex1@test.local", "--file", jexPath).CombinedOutput()
	if err != nil {
		t.Fatalf("noplin export: %v\n%s", err, out)
	}

	// Import into a second account and sync it down with a fresh client.
	h.CreateUser(t, "jex2@test.local", "integration-pass-1", false)
	out, err = exec.Command(h.BinPath, "import", "--config", h.ConfigPath,
		"--email", "jex2@test.local", "--file", jexPath).CombinedOutput()
	if err != nil {
		t.Fatalf("noplin import: %v\n%s", err, out)
	}
	c2 := NewClient(t, h.BaseURL, "jex2@test.local", "integration-pass-1")
	c2.Configure(t)
	mustSync(t, c2, "c2 pull imported")
	mustRun(t, c2, "use", "JexBook")
	ls := mustRun(t, c2, "ls")
	for _, want := range []string{"Jex Note One", "Jex Note Two"} {
		if !strings.Contains(ls, want) {
			t.Fatalf("imported note %q missing after sync:\n%s", want, ls)
		}
	}
	if catOut := mustRun(t, c2, "cat", "Jex Note One"); !strings.Contains(catOut, "first note body") {
		t.Fatalf("imported note body wrong:\n%s", catOut)
	}

	// The official client must accept our JEX directly.
	c3 := NewClient(t, h.BaseURL, "unused@test.local", "unused")
	if out, err := c3.Run("import", jexPath); err != nil {
		t.Fatalf("official joplin CLI rejected our JEX: %v\n%s", err, out)
	}
	mustRun(t, c3, "use", "JexBook")
	ls = mustRun(t, c3, "ls")
	for _, want := range []string{"Jex Note One", "Jex Note Two"} {
		if !strings.Contains(ls, want) {
			t.Fatalf("official importer lost %q:\n%s", want, ls)
		}
	}
}
