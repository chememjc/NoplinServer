//go:build integration

package integration

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// serverLogTail returns the server stderr log content written after offset.
func serverLogTail(t *testing.T, h *Harness, offset int64) string {
	t.Helper()
	b, err := os.ReadFile(h.StderrPath)
	if err != nil {
		t.Fatalf("read server log: %v", err)
	}
	if int64(len(b)) < offset {
		return string(b)
	}
	return string(b[offset:])
}

func serverLogSize(t *testing.T, h *Harness) int64 {
	t.Helper()
	fi, err := os.Stat(h.StderrPath)
	if err != nil {
		return 0
	}
	return fi.Size()
}

// countItemContentGETs counts per-item content downloads ("GET
// .../root:/<32hex>.md:/content") in a server-log slice — the requests
// delta-with-items exists to eliminate.
func countItemContentGETs(logSlice string) int {
	n := 0
	for _, line := range strings.Split(logSlice, "\n") {
		if !strings.Contains(line, "GET") {
			continue
		}
		if strings.Contains(line, ".md:/content") {
			n++
		}
	}
	return n
}

// clientLog returns the joplin CLI profile's log.txt contents.
func clientLog(t *testing.T, c *JoplinCLI) string {
	t.Helper()
	b, _ := os.ReadFile(filepath.Join(c.ProfileDir, "log.txt"))
	return string(b)
}

// TestDeltaWithItemsSkipsItemFetches: with the feature on (the default), a
// fresh client's first sync must consume item contents from the delta's
// jopItem payload — zero per-item .md content GETs — and the data must arrive
// intact, including typed fields (todo timestamps, tags).
func TestDeltaWithItemsSkipsItemFetches(t *testing.T) {
	h, c1 := startWithUser(t, "jopitem@test.local")

	mustRun(t, c1, "mkbook", "JopBook")
	mustRun(t, c1, "use", "JopBook")
	mustRun(t, c1, "mknote", "Plain Note")
	mustRun(t, c1, "set", "Plain Note", "body", "JOPITEM-BODY-MARKER")
	mustRun(t, c1, "mktodo", "Buy milk")
	mustRun(t, c1, "todo", "toggle", "Buy milk") // sets todo_completed (a typed ms field)
	mustRun(t, c1, "tag", "add", "jopitag", "Plain Note")
	mustSync(t, c1, "c1 push")

	before := serverLogSize(t, h)
	c2 := NewClient(t, h.BaseURL, "jopitem@test.local", "integration-pass-1")
	c2.Configure(t)
	mustSync(t, c2, "c2 pull (delta-with-items)")

	// The client must have flipped into delta-with-items mode...
	if log := clientLog(t, c2); !strings.Contains(log, "supportsDeltaWithItems =  true") &&
		!strings.Contains(log, "supportsDeltaWithItems = true") {
		t.Logf("client log did not record supportsDeltaWithItems=true (log format may differ); relying on server-side assertion")
	}
	// ...and therefore made no per-item content GETs during the pull.
	if n := countItemContentGETs(serverLogTail(t, h, before)); n != 0 {
		t.Errorf("delta-with-items on: expected 0 per-item content GETs during c2 sync, saw %d", n)
	}

	// Content and typed fields arrived intact through jopItem.
	mustRun(t, c2, "use", "JopBook")
	if out := mustRun(t, c2, "cat", "Plain Note"); !strings.Contains(out, "JOPITEM-BODY-MARKER") {
		t.Fatalf("note body did not arrive via jopItem:\n%s", out)
	}
	if out := mustRun(t, c2, "ls", "-l"); !strings.Contains(out, "Buy milk") {
		t.Fatalf("todo did not arrive:\n%s", out)
	}
	if out := mustRun(t, c2, "tag", "list", "jopitag"); !strings.Contains(out, "Plain Note") {
		t.Fatalf("tag link did not arrive:\n%s", out)
	}

	// Two-way still converges (c2 edits, c1 pulls through jopItem too).
	mustRun(t, c2, "set", "Plain Note", "body", "EDITED-VIA-JOPITEM")
	mustSync(t, c2, "c2 push edit")
	mustSync(t, c1, "c1 pull edit")
	if out := mustRun(t, c1, "cat", "Plain Note"); !strings.Contains(out, "EDITED-VIA-JOPITEM") {
		t.Fatalf("c1 did not converge on c2's edit:\n%s", out)
	}
}

// TestDeltaWithItemsDisabledFallback: with the kill switch off, the wire
// shape has no jopItem key, the client falls back to per-item fetches, and
// sync still converges.
func TestDeltaWithItemsDisabledFallback(t *testing.T) {
	h := &Harness{ExtraConfig: "[features]\ndelta_with_items = false\n"}
	h.StartServer(t)
	h.CreateUser(t, "nojopitem@test.local", "integration-pass-1", false)
	c1 := NewClient(t, h.BaseURL, "nojopitem@test.local", "integration-pass-1")
	c1.Configure(t)

	mustRun(t, c1, "mkbook", "OffBook")
	mustRun(t, c1, "use", "OffBook")
	mustRun(t, c1, "mknote", "Off Note")
	mustRun(t, c1, "set", "Off Note", "body", "FALLBACK-BODY-MARKER")
	mustSync(t, c1, "c1 push (feature off)")

	before := serverLogSize(t, h)
	c2 := NewClient(t, h.BaseURL, "nojopitem@test.local", "integration-pass-1")
	c2.Configure(t)
	mustSync(t, c2, "c2 pull (feature off)")

	// The classic path: the client must have fetched item contents itself.
	if n := countItemContentGETs(serverLogTail(t, h, before)); n == 0 {
		t.Errorf("feature off: expected per-item content GETs during c2 sync, saw none")
	}
	mustRun(t, c2, "use", "OffBook")
	if out := mustRun(t, c2, "cat", "Off Note"); !strings.Contains(out, "FALLBACK-BODY-MARKER") {
		t.Fatalf("note did not arrive with feature off:\n%s", out)
	}
}

// TestDeltaWithItemsE2EE: encrypted items ride through jopItem (ciphertext
// props inline) and a second client can still decrypt them with the master
// password — the full E2EE round trip under delta-with-items.
func TestDeltaWithItemsE2EE(t *testing.T) {
	h, c1 := startWithUser(t, "jopitem-e2ee@test.local")

	mustRun(t, c1, "config", "encryption.masterPassword", "jopitem-e2ee-pw")
	mustRun(t, c1, "e2ee", "enable", "--password", "jopitem-e2ee-pw")
	mustRun(t, c1, "mkbook", "CipherBook")
	mustRun(t, c1, "use", "CipherBook")
	mustRun(t, c1, "mknote", "Cipher Note")
	mustRun(t, c1, "set", "Cipher Note", "body", "E2EE-JOPITEM-MARKER")
	mustSync(t, c1, "c1 encrypted push")

	before := serverLogSize(t, h)
	c2 := NewClient(t, h.BaseURL, "jopitem-e2ee@test.local", "integration-pass-1")
	c2.Configure(t)
	// The master password must be set BEFORE the first sync so the pulled
	// master key loads and the decryption worker can run.
	mustRun(t, c2, "config", "encryption.masterPassword", "jopitem-e2ee-pw")
	mustSync(t, c2, "c2 encrypted pull")
	if n := countItemContentGETs(serverLogTail(t, h, before)); n != 0 {
		t.Errorf("encrypted pull should also ride jopItem: saw %d per-item GETs", n)
	}

	// Decrypt on c2 and verify the plaintext survived the inline path. The
	// CLI loads master keys from the local sync info at app start, so the
	// first `e2ee decrypt` invocation after the initial sync can race the key
	// becoming available ("no master key is currently loaded") — re-sync and
	// retry a few times to make this deterministic.
	decrypted := false
	for attempt := 0; attempt < 4 && !decrypted; attempt++ {
		out, err := c2.Run("e2ee", "decrypt")
		if err == nil && !strings.Contains(out, "no master key is currently loaded") {
			decrypted = true
			break
		}
		t.Logf("e2ee decrypt attempt %d: %v\n%s", attempt+1, err, out)
		mustSync(t, c2, "c2 re-sync before decrypt retry")
	}
	if !decrypted {
		t.Fatal("c2 never managed to load the master key for e2ee decrypt")
	}
	mustRun(t, c2, "use", "CipherBook")
	if out := mustRun(t, c2, "cat", "Cipher Note"); !strings.Contains(out, "E2EE-JOPITEM-MARKER") {
		t.Fatalf("encrypted note did not decrypt on c2 after jopItem sync:\n%s", out)
	}
}
