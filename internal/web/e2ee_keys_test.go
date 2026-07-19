package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"curtisanalytical.com/noplin/internal/store"
)

// seedInfoJSON writes an info.json for the given user id through the normal
// write path.
func seedInfoJSON(t *testing.T, e *testEnv, email, content string) {
	t.Helper()
	u, err := e.st.Read().UserByEmail(context.Background(), email)
	if err != nil || u == nil {
		t.Fatalf("lookup %s: %v", email, err)
	}
	if _, err := e.items.Save(context.Background(), u, "info.json", []byte(content), ""); err != nil {
		t.Fatalf("seed info.json for %s: %v", email, err)
	}
}

const testPpkJSON = `{"id":"ppk1234567890abcdef1234567890abcd","keySize":2048,` +
	`"publicKey":"-----BEGIN RSA PUBLIC KEY-----\nAAAA\n-----END RSA PUBLIC KEY-----",` +
	`"privateKey":{"encryptionMethod":4,"ciphertext":"{\"iv\":\"x\"}"},"createdTime":1700000000000}`

// validSealedEntry is a well-formed method-6 (RSA-sealed) master-key entry.
const validSealedEntry = `{"id":"aaaabbbbccccddddeeeeffff00001111","encryption_method":6,` +
	`"checksum":"","content":"{\"ppkId\":\"ppk1234567890abcdef1234567890abcd\",\"ciphertext\":\"QUJD\"}"}`

func TestE2EEKeysEndpoint(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)

	// Without info.json: null ppk, empty master keys.
	resp, body := e.get("/e2ee/keys")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	var empty struct {
		PPK        json.RawMessage   `json:"ppk"`
		MasterKeys []json.RawMessage `json:"masterKeys"`
	}
	if err := json.Unmarshal([]byte(body), &empty); err != nil {
		t.Fatalf("parse: %v (%s)", err, body)
	}
	if string(empty.PPK) != "null" || len(empty.MasterKeys) != 0 {
		t.Fatalf("expected null ppk and no keys, got %s", body)
	}

	// Seed info.json with a ppk (including fields we don't model, which must
	// pass through) and a master key.
	seedInfoJSON(t, e, userEmail, `{"version":3,`+
		`"ppk":{"value":`+testPpkJSON+`},`+
		`"activeMasterKeyId":{"value":"mk111"},`+
		`"masterKeys":[{"id":"mk111","encryption_method":8,"content":"{\"salt\":\"s\"}","checksum":"","extra_field":42}]}`)

	_, body = e.get("/e2ee/keys")
	var got struct {
		PPK struct {
			ID         string `json:"id"`
			KeySize    int    `json:"keySize"`
			PrivateKey struct {
				EncryptionMethod int    `json:"encryptionMethod"`
				Ciphertext       string `json:"ciphertext"`
			} `json:"privateKey"`
			CreatedTime int64 `json:"createdTime"`
		} `json:"ppk"`
		ActiveMasterKeyID string           `json:"activeMasterKeyId"`
		MasterKeys        []map[string]any `json:"masterKeys"`
	}
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("parse: %v (%s)", err, body)
	}
	if got.PPK.ID != "ppk1234567890abcdef1234567890abcd" || got.PPK.KeySize != 2048 ||
		got.PPK.PrivateKey.EncryptionMethod != 4 || got.PPK.CreatedTime != 1700000000000 {
		t.Fatalf("ppk not passed through verbatim: %s", body)
	}
	if got.ActiveMasterKeyID != "mk111" || len(got.MasterKeys) != 1 {
		t.Fatalf("master keys wrong: %s", body)
	}
	if got.MasterKeys[0]["extra_field"] != float64(42) {
		t.Fatalf("unknown master-key fields must pass through: %v", got.MasterKeys[0])
	}
}

func TestE2EERecipientKey(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	seedInfoJSON(t, e, adminEmail, `{"ppk":{"value":`+testPpkJSON+`}}`)

	resp, body := e.get("/e2ee/recipient_key?email=" + url.QueryEscape(adminEmail))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	var got struct {
		ID        string `json:"id"`
		KeySize   int    `json:"keySize"`
		PublicKey string `json:"publicKey"`
	}
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("parse: %v", err)
	}
	// The id must be the recipient's PPK id — not their account id.
	if got.ID != "ppk1234567890abcdef1234567890abcd" || got.KeySize != 2048 ||
		!strings.Contains(got.PublicKey, "BEGIN RSA PUBLIC KEY") {
		t.Fatalf("wrong recipient key payload: %s", body)
	}

	// Anti-enumeration: an unknown email answers exactly like a known user
	// without a ppk — 200 with empty fields.
	respUnknown, bodyUnknown := e.get("/e2ee/recipient_key?email=nobody@test.local")
	if respUnknown.StatusCode != http.StatusOK {
		t.Fatalf("unknown email: status %d, want 200", respUnknown.StatusCode)
	}
	respNoPpk, bodyNoPpk := e.get("/e2ee/recipient_key?email=" + url.QueryEscape(userEmail))
	if respNoPpk.StatusCode != http.StatusOK || bodyUnknown != bodyNoPpk {
		t.Fatalf("unknown email must be indistinguishable from no-ppk user: %q vs %q", bodyUnknown, bodyNoPpk)
	}
	if resp, _ := e.get("/e2ee/recipient_key"); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("missing email: status %d, want 400", resp.StatusCode)
	}
}

func TestE2EEMasterKeyAddValidationAndUpsert(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()

	// No info.json yet: refuse (the server never creates it).
	resp := e.postForm("/e2ee/master_keys", url.Values{"csrf": {token}, "master_key": {validSealedEntry}})
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("no info.json: status %d, want 404", resp.StatusCode)
	}

	seedInfoJSON(t, e, userEmail, `{"version":3,"e2ee":{"value":true},`+
		`"masterKeys":[{"id":"mk000000000000000000000000000000","encryption_method":8,"content":"{\"salt\":\"a\"}","checksum":""}]}`)

	// Rejected shapes: non-JSON, bad id, bad method, plaintext content.
	for name, bad := range map[string]string{
		"not json":          "plain garbage",
		"bad id":            `{"id":"../evil","encryption_method":8,"content":"{\"salt\":\"a\"}"}`,
		"bad method":        `{"id":"aaaabbbbccccddddeeeeffff00001111","encryption_method":11,"content":"{\"salt\":\"a\"}"}`,
		"plaintext content": `{"id":"aaaabbbbccccddddeeeeffff00001111","encryption_method":8,"content":"deadbeefcafe"}`,
	} {
		resp := e.postForm("/e2ee/master_keys", url.Values{"csrf": {token}, "master_key": {bad}})
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s: status %d, want 400", name, resp.StatusCode)
		}
	}

	// Valid new entry appends; other info.json content is preserved.
	resp = e.postForm("/e2ee/master_keys", url.Values{"csrf": {token},
		"master_key": {`{"id":"aaaabbbbccccddddeeeeffff00001111","encryption_method":8,"checksum":"","content":"{\"salt\":\"b\",\"iv\":\"c\",\"ct\":\"d\"}"}`}})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("append: status %d", resp.StatusCode)
	}
	info := readInfoJSON(t, e)
	if len(info.MasterKeys) != 2 {
		t.Fatalf("want 2 master keys, got %d", len(info.MasterKeys))
	}
	if v, ok := info.Rest["e2ee"]; !ok || string(v) != `{"value":true}` {
		t.Fatalf("unrelated info.json keys must be preserved: %v", info.Rest)
	}

	// Same id again replaces, not appends.
	resp = e.postForm("/e2ee/master_keys", url.Values{"csrf": {token},
		"master_key": {`{"id":"aaaabbbbccccddddeeeeffff00001111","encryption_method":8,"checksum":"","content":"{\"salt\":\"z\"}"}`}})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("replace: status %d", resp.StatusCode)
	}
	info = readInfoJSON(t, e)
	if len(info.MasterKeys) != 2 {
		t.Fatalf("replace must not append: got %d keys", len(info.MasterKeys))
	}
	found := false
	for _, mk := range info.MasterKeys {
		if mk.ID == "aaaabbbbccccddddeeeeffff00001111" && strings.Contains(mk.Content, `\"salt\":\"z\"`) == false &&
			strings.Contains(mk.Content, `"salt":"z"`) {
			found = true
		}
	}
	if !found {
		t.Fatalf("replaced entry not found: %+v", info.MasterKeys)
	}
}

type infoJSONView struct {
	MasterKeys []struct {
		ID      string `json:"id"`
		Content string `json:"content"`
	}
	Rest map[string]json.RawMessage
}

func readInfoJSON(t *testing.T, e *testEnv) infoJSONView {
	t.Helper()
	it, err := e.st.Read().ItemByName(context.Background(), e.userID, "info.json")
	if err != nil || it == nil {
		t.Fatalf("read info.json: %v", err)
	}
	var rest map[string]json.RawMessage
	if err := json.Unmarshal(it.Content, &rest); err != nil {
		t.Fatalf("info.json not JSON: %v", err)
	}
	var view infoJSONView
	if raw, ok := rest["masterKeys"]; ok {
		if err := json.Unmarshal(raw, &view.MasterKeys); err != nil {
			t.Fatalf("masterKeys: %v", err)
		}
	}
	delete(rest, "masterKeys")
	view.Rest = rest
	return view
}

// shareWithRecipient creates a folder share owned by the logged-in test user
// and invites adminEmail, returning the share and membership ids.
func shareWithRecipient(t *testing.T, e *testEnv, token, folderID string) (shareID, shareUserID string) {
	t.Helper()
	ctx := context.Background()
	if resp := e.postForm("/notebooks/"+folderID+"/share", url.Values{"csrf": {token}}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("share status %d", resp.StatusCode)
	}
	share, err := e.st.Read().ShareByFolder(ctx, e.userID, folderID)
	if err != nil || share == nil {
		t.Fatalf("share not created: %v", err)
	}
	if resp := e.postForm("/shares/"+share.ID+"/invite", url.Values{"csrf": {token}, "email": {adminEmail}}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("invite status %d", resp.StatusCode)
	}
	admin, _ := e.st.Read().UserByEmail(ctx, adminEmail)
	su, _ := e.st.Read().ShareUserByShareAndUser(ctx, share.ID, admin.ID)
	if su == nil {
		t.Fatal("membership not created")
	}
	return share.ID, su.ID
}

func TestShareUserSetMasterKey(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Vault", token)
	_, suID := shareWithRecipient(t, e, token, folderID)
	ctx := context.Background()

	// Malformed sealed key: rejected, nothing stored.
	if resp := e.postForm("/share_users/"+suID+"/master_key", url.Values{"csrf": {token}, "master_key": {"not json"}}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("malformed: status %d", resp.StatusCode)
	}
	su, _ := e.st.Read().ShareUserByID(ctx, suID)
	if su.MasterKey != "" {
		t.Fatalf("malformed key must not be stored")
	}

	// Owner stores a valid sealed key.
	if resp := e.postForm("/share_users/"+suID+"/master_key", url.Values{"csrf": {token}, "master_key": {validSealedEntry}}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("reseal: status %d", resp.StatusCode)
	}
	su, _ = e.st.Read().ShareUserByID(ctx, suID)
	if su.MasterKey != validSealedEntry {
		t.Fatalf("sealed key not stored: %q", su.MasterKey)
	}

	// The recipient (not the owner) must not be able to overwrite it.
	e.login(adminEmail, adminPass)
	adminToken := e.csrf()
	other := strings.Replace(validSealedEntry, "QUJD", "WFla", 1)
	if resp := e.postForm("/share_users/"+suID+"/master_key", url.Values{"csrf": {adminToken}, "master_key": {other}}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("recipient reseal: status %d", resp.StatusCode)
	}
	su, _ = e.st.Read().ShareUserByID(ctx, suID)
	if su.MasterKey != validSealedEntry {
		t.Fatalf("non-owner must not modify the sealed key")
	}
}

func TestShareInviteEncryptedRequiresSealedKey(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Secrets", token)
	ctx := context.Background()

	if resp := e.postForm("/notebooks/"+folderID+"/share", url.Values{"csrf": {token}}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("share status %d", resp.StatusCode)
	}
	share, _ := e.st.Read().ShareByFolder(ctx, e.userID, folderID)
	// Mark the share E2EE-encrypted (as a client-created share would be).
	share.MasterKeyID = "mkfolder000000000000000000000000"
	if err := e.st.WriteTx(ctx, func(q store.Q) error { return q.UpdateShare(ctx, share) }); err != nil {
		t.Fatal(err)
	}

	// Invite without a sealed key: refused, no membership row.
	if resp := e.postForm("/shares/"+share.ID+"/invite", url.Values{"csrf": {token}, "email": {adminEmail}}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("invite status %d", resp.StatusCode)
	}
	admin, _ := e.st.Read().UserByEmail(ctx, adminEmail)
	if su, _ := e.st.Read().ShareUserByShareAndUser(ctx, share.ID, admin.ID); su != nil {
		t.Fatalf("encrypted share must not gain a recipient without a sealed key")
	}

	// Invite with a sealed key: accepted and stored.
	if resp := e.postForm("/shares/"+share.ID+"/invite", url.Values{"csrf": {token}, "email": {adminEmail}, "master_key": {validSealedEntry}}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("sealed invite status %d", resp.StatusCode)
	}
	su, _ := e.st.Read().ShareUserByShareAndUser(ctx, share.ID, admin.ID)
	if su == nil || su.MasterKey != validSealedEntry {
		t.Fatalf("sealed key not stored on invite")
	}
}
