package web

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestRSAConformanceNode runs the browser RSA/PPK crypto (noplin-rsa.js plus
// the share-key additions in noplin-e2ee.js) under Node against node-rsa and
// @joplin/lib as oracles, proving seal/unseal interoperability with real
// Joplin clients. Skipped when node is unavailable; the harness itself exits 0
// when the integration node_modules are absent.
func TestRSAConformanceNode(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not found; skipping RSA JS conformance harness")
	}
	harness, _ := filepath.Abs(filepath.Join("..", "..", "testdata", "rsa", "conformance.mjs"))
	cmd := exec.Command(node, harness)
	out, err := cmd.CombinedOutput()
	t.Logf("conformance harness output:\n%s", out)
	if err != nil {
		t.Fatalf("RSA conformance harness failed: %v", err)
	}
	if !strings.Contains(string(out), "ALL PASSED") && !strings.Contains(string(out), "SKIP: node-rsa not available") {
		t.Fatalf("RSA conformance harness did not report ALL PASSED")
	}
}
