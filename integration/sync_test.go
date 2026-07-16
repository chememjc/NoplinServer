//go:build integration

package integration

import (
	"os"
	"strings"
	"testing"
)

// TestFirstSync drives the full loop: start the real noplin server, create a
// user via the noplin CLI, configure a joplin CLI profile against it, create
// a notebook and a note, sync, then sync a second fresh profile for the same
// user and confirm the notebook shows up.
//
// NOTE ON EXPECTED STATUS: this test was written against a server build that
// only implemented GET /api/ping, at which point it was expected to FAIL
// (the joplin CLI would get 404s for /api/sessions etc. and sync would
// error out). internal/ is under concurrent, active development; if sync
// endpoints land after this file was written, the test may legitimately go
// green (as it did on the run this harness was verified against - see the
// integration/ delivery report for the exact request sequence observed).
// Either outcome is fine: this test's job is to exercise the harness
// end-to-end against whatever the server currently implements, and via
// t.Logf/the server debug log, to show exactly which HTTP requests the real
// joplin CLI issues, in order.
func TestFirstSync(t *testing.T) {
	h := &Harness{}
	h.StartServer(t)

	const email = "a@test.local"
	const password = "correct-horse-battery-staple"
	h.CreateUser(t, email, password, false)

	client1 := NewClient(t, h.BaseURL, email, password)
	client1.Configure(t)

	if out, err := client1.Run("mkbook", "TestBook"); err != nil {
		t.Fatalf("mkbook TestBook failed: %v\n%s", err, out)
	}
	if out, err := client1.Run("use", "TestBook"); err != nil {
		t.Fatalf("use TestBook failed: %v\n%s", err, out)
	}
	if out, err := client1.Run("mknote", "Hello Note"); err != nil {
		t.Fatalf("mknote failed: %v\n%s", err, out)
	}

	syncOut, syncErr := client1.Sync()
	t.Logf("client1 sync output:\n%s", syncOut)
	if syncErr != nil {
		t.Errorf("client1 sync returned error: %v", syncErr)
	}
	assertNoErrorLines(t, syncOut, "client1 sync")

	// Second, independent profile for the same account: this is the real
	// test of whether data round-tripped through the server.
	client2 := NewClient(t, h.BaseURL, email, password)
	client2.Configure(t)

	syncOut2, syncErr2 := client2.Sync()
	t.Logf("client2 sync output:\n%s", syncOut2)
	if syncErr2 != nil {
		t.Errorf("client2 sync returned error: %v", syncErr2)
	}
	assertNoErrorLines(t, syncOut2, "client2 sync")

	lsOut, lsErr := client2.Run("ls", "-l", "/")
	t.Logf("client2 ls -l / output:\n%s", lsOut)
	if lsErr != nil {
		t.Errorf("client2 ls -l failed: %v", lsErr)
	}
	if !strings.Contains(lsOut, "TestBook") {
		t.Errorf("expected client2 to see TestBook after sync, got:\n%s", lsOut)
	}

	t.Logf("server stderr log (access log lines show every HTTP request the joplin CLI made): %s", h.StderrPath)
	logBody, readErr := os.ReadFile(h.StderrPath)
	if readErr == nil {
		t.Logf("full server debug log:\n%s", logBody)
	}
}

// assertNoErrorLines fails the test (as an Error, not Fatal, so the rest of
// the flow still runs and reports) if any line of joplin CLI output
// contains "error" or "Error".
func assertNoErrorLines(t *testing.T, output, label string) {
	t.Helper()
	for _, line := range strings.Split(output, "\n") {
		if strings.Contains(line, "error") || strings.Contains(line, "Error") {
			t.Errorf("%s: output contains an error line: %q", label, line)
		}
	}
}
