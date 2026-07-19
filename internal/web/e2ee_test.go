package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestE2EEConformanceNode runs the browser E2EE crypto (noplin-e2ee.js) under
// Node against real Joplin ciphertext and asserts exact plaintext recovery plus
// a full encrypt->decrypt round-trip. Skipped when node is unavailable.
func TestE2EEConformanceNode(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not found; skipping E2EE JS conformance harness")
	}
	harness, _ := filepath.Abs(filepath.Join("..", "..", "testdata", "e2ee", "conformance.mjs"))
	cmd := exec.Command(node, harness)
	out, err := cmd.CombinedOutput()
	t.Logf("conformance harness output:\n%s", out)
	if err != nil {
		t.Fatalf("E2EE conformance harness failed: %v", err)
	}
	if !strings.Contains(string(out), "ALL PASSED") {
		t.Fatalf("E2EE conformance harness did not report ALL PASSED")
	}
}

type cliVectors struct {
	MasterPassword    string `json:"master_password"`
	ActiveMasterKeyID string `json:"active_master_key_id"`
	MasterKeys        []struct {
		ID               string `json:"id"`
		EncryptionMethod int    `json:"encryption_method"`
		Content          string `json:"content"`
		Checksum         string `json:"checksum"`
	} `json:"master_keys"`
	Items []struct {
		Name       string `json:"name"`
		Type       int    `json:"type_"`
		CipherText string `json:"cipher_text"`
	} `json:"items"`
}

func loadCLIVectors(t *testing.T) cliVectors {
	t.Helper()
	p, _ := filepath.Abs(filepath.Join("..", "..", "testdata", "e2ee", "joplin_cli_vectors.json"))
	b, err := os.ReadFile(p)
	if err != nil {
		t.Skipf("joplin_cli_vectors.json not available: %v", err)
	}
	var v cliVectors
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatalf("parse vectors: %v", err)
	}
	return v
}

// TestE2EERawEndpoints checks the key-blind web endpoints: GET returns the
// stored ciphertext and encrypted master keys; POST stores a JED blob and
// rejects anything that is not encrypted.
func TestE2EERawEndpoints(t *testing.T) {
	v := loadCLIVectors(t)
	note := findByType(v, 1)
	if note == nil {
		t.Fatal("no note in vectors")
	}

	e := newTestEnv(t)
	e.login(userEmail, userPass)
	ctx := context.Background()

	// Seed an encrypted note item and the user's info.json (holding the
	// encrypted master keys) directly through the write path.
	noteContent := strings.Join([]string{
		"id: " + strings.TrimSuffix(note.name(), ".md"),
		"parent_id: ",
		"updated_time: 2026-07-19T00:58:53.837Z",
		"encryption_cipher_text: " + note.CipherText,
		"encryption_applied: 1",
		"type_: 1",
	}, "\n")
	if _, err := e.items.Save(ctx, e.user, note.name(), []byte(noteContent), ""); err != nil {
		t.Fatalf("seed encrypted note: %v", err)
	}
	info := map[string]any{
		"activeMasterKeyId": map[string]any{"value": v.ActiveMasterKeyID},
		"masterKeys": []map[string]any{{
			"id": v.MasterKeys[0].ID, "encryption_method": v.MasterKeys[0].EncryptionMethod,
			"content": v.MasterKeys[0].Content, "checksum": v.MasterKeys[0].Checksum,
		}},
	}
	infoBytes, _ := json.Marshal(info)
	if _, err := e.items.Save(ctx, e.user, "info.json", infoBytes, ""); err != nil {
		t.Fatalf("seed info.json: %v", err)
	}

	jopID := strings.TrimSuffix(note.name(), ".md")

	// GET /raw returns cipher text + master keys.
	resp, body := e.get("/notes/" + jopID + "/raw")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET raw status %d body %s", resp.StatusCode, body)
	}
	var raw e2eeRawResponse
	if err := json.Unmarshal([]byte(body), &raw); err != nil {
		t.Fatalf("parse raw json: %v (%s)", err, body)
	}
	if !raw.Encrypted || raw.CipherText != note.CipherText {
		t.Fatalf("raw cipher text mismatch: encrypted=%v", raw.Encrypted)
	}
	if raw.ActiveMasterKeyID != v.ActiveMasterKeyID {
		t.Fatalf("active master key id mismatch: %q", raw.ActiveMasterKeyID)
	}
	if len(raw.MasterKeys) != 1 || raw.MasterKeys[0].Content != v.MasterKeys[0].Content {
		t.Fatalf("master keys not returned correctly: %+v", raw.MasterKeys)
	}

	csrf := e.csrf()

	// POST /raw with a non-JED body is rejected (never store plaintext here).
	resp2 := e.postForm("/notes/"+jopID+"/raw", url.Values{"csrf": {csrf}, "cipher_text": {"this is plaintext, not encrypted"}})
	if resp2.StatusCode != http.StatusBadRequest {
		t.Fatalf("POST plaintext must be 400, got %d", resp2.StatusCode)
	}

	// POST /raw with a valid JED blob is accepted and updates the stored item.
	newBlob := note.CipherText // any valid JED blob; content is opaque to the server
	resp3 := e.postForm("/notes/"+jopID+"/raw", url.Values{"csrf": {csrf}, "cipher_text": {newBlob}})
	if resp3.StatusCode != http.StatusOK {
		t.Fatalf("POST JED blob status %d", resp3.StatusCode)
	}
	it, err := e.st.Read().ItemByJopID(ctx, e.userID, jopID)
	if err != nil || it == nil {
		t.Fatalf("reload item: %v", err)
	}
	if !it.JopEncryptionApplied || !strings.Contains(string(it.Content), newBlob) {
		t.Fatalf("stored item did not keep the ciphertext / encryption flag")
	}
}

func findByType(v cliVectors, typ int) *vecItem {
	for i := range v.Items {
		if v.Items[i].Type == typ {
			return &vecItem{v.Items[i].Name, v.Items[i].Type, v.Items[i].CipherText}
		}
	}
	return nil
}

type vecItem struct {
	Name       string
	Type       int
	CipherText string
}

func (i *vecItem) name() string { return i.Name }
