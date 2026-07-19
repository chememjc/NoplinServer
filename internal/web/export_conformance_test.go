package web

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestExportConformanceNode runs the browser decrypted-export stack (the USTAR
// writer noplin-tar.js and the DOM-free core noplin-export-core.js, decrypting
// with noplin-e2ee.js) under Node against an in-memory account fixture,
// proving the produced JEX archive extracts with the system tar and that every
// entry — verbatim plaintext, decrypted notes, and a decrypted resource blob —
// matches its original. Skipped when node is unavailable.
func TestExportConformanceNode(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not found; skipping export JS conformance harness")
	}
	harness, _ := filepath.Abs(filepath.Join("..", "..", "testdata", "export", "conformance.mjs"))
	cmd := exec.Command(node, harness)
	out, err := cmd.CombinedOutput()
	t.Logf("conformance harness output:\n%s", out)
	if err != nil {
		t.Fatalf("export conformance harness failed: %v", err)
	}
	if !strings.Contains(string(out), "ALL PASSED") {
		t.Fatalf("export conformance harness did not report ALL PASSED")
	}
}
