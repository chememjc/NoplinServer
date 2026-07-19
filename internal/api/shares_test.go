package api

import (
	"context"
	"strings"
	"testing"
	"time"

	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/store"
)

// shareRespJSON mirrors shareJSON, the wire type toShareJSON produces.
type shareRespJSON struct {
	ID          string `json:"id"`
	Type        int    `json:"type"`
	FolderID    string `json:"folder_id"`
	NoteID      string `json:"note_id"`
	MasterKeyID string `json:"master_key_id"`
}

// serializedFolder builds the raw serialized-item bytes for a root Joplin
// notebook (folder): title block, no body block, type_: 2.
func serializedFolder(id, title string, updated time.Time) []byte {
	ts := updated.UTC().Format("2006-01-02T15:04:05.000Z")
	return []byte(title + "\n\n" +
		"id: " + id + "\n" +
		"parent_id: \n" +
		"created_time: " + ts + "\n" +
		"updated_time: " + ts + "\n" +
		"type_: 2")
}

// TestShareCreatePersistsMasterKeyID covers BUG 2: POST /api/shares must
// thread master_key_id through to the stored share, an idempotent re-POST
// with a new non-empty value must update it, and re-POSTing with an empty
// value must never clear a previously stored one. GET /api/shares must
// reflect the same value.
func TestShareCreatePersistsMasterKeyID(t *testing.T) {
	e := newTestEnv(t)
	folderID := strings.Repeat("f1", 16)
	status, body, _ := e.request(t, "PUT", "/api/items/root:/"+folderID+".md:/content",
		"application/octet-stream", serializedFolder(folderID, "Team", time.Now()), nil)
	if status != 200 {
		t.Fatalf("create folder: %d %s", status, body)
	}

	var share shareRespJSON
	if status := e.requestJSON(t, "POST", "/api/shares",
		map[string]string{"folder_id": folderID, "master_key_id": "mk1"}, &share); status != 200 {
		t.Fatalf("share create status %d", status)
	}
	if share.FolderID != folderID {
		t.Fatalf("folder_id = %q, want %q", share.FolderID, folderID)
	}
	if share.MasterKeyID != "mk1" {
		t.Fatalf("master_key_id = %q, want mk1", share.MasterKeyID)
	}

	// Re-POST (idempotent create) with a different non-empty master_key_id
	// updates the stored value.
	var share2 shareRespJSON
	if status := e.requestJSON(t, "POST", "/api/shares",
		map[string]string{"folder_id": folderID, "master_key_id": "mk2"}, &share2); status != 200 {
		t.Fatalf("re-share status %d", status)
	}
	if share2.ID != share.ID {
		t.Fatal("re-sharing should return the existing share id")
	}
	if share2.MasterKeyID != "mk2" {
		t.Fatalf("master_key_id after update = %q, want mk2", share2.MasterKeyID)
	}

	// Re-POST with an empty master_key_id must not clear the stored value.
	var share3 shareRespJSON
	if status := e.requestJSON(t, "POST", "/api/shares",
		map[string]string{"folder_id": folderID}, &share3); status != 200 {
		t.Fatalf("re-share (empty mk) status %d", status)
	}
	if share3.MasterKeyID != "mk2" {
		t.Fatalf("master_key_id after empty re-share = %q, want mk2 (unchanged)", share3.MasterKeyID)
	}

	// GET /api/shares list reflects the persisted value.
	var list struct {
		Items []shareRespJSON `json:"items"`
	}
	if status := e.requestJSON(t, "GET", "/api/shares", nil, &list); status != 200 {
		t.Fatalf("list status %d", status)
	}
	found := false
	for _, sh := range list.Items {
		if sh.ID == share.ID {
			found = true
			if sh.MasterKeyID != "mk2" {
				t.Fatalf("listed master_key_id = %q, want mk2", sh.MasterKeyID)
			}
		}
	}
	if !found {
		t.Fatal("created share not present in GET /api/shares list")
	}
}

// TestUserPublicKey covers BUG 1: the response must carry the ppk's own id
// and keySize (not the account id), for a user who published one; a user
// with no ppk gets today's empty best-effort fields; an unknown email 404s.
func TestUserPublicKey(t *testing.T) {
	e := newTestEnv(t)

	// A second user with a ppk published in info.json.
	withKey := &model.User{ID: model.NewID(), Email: "withkey@test.local", PasswordHash: "x",
		Enabled: true, CreatedTime: 1, UpdatedTime: 1}
	// A third user with no info.json at all.
	noKey := &model.User{ID: model.NewID(), Email: "nokey@test.local", PasswordHash: "x",
		Enabled: true, CreatedTime: 1, UpdatedTime: 1}

	const ppkID = "abcdefghijklmnopqrstuvwxyz012345" // 32-char nanoid-shaped id
	const pubKey = "-----BEGIN PUBLIC KEY-----\nFAKE\n-----END PUBLIC KEY-----"
	info := []byte(`{"version":3,"ppk":{"value":{"id":"` + ppkID + `","keySize":2048,"publicKey":"` +
		strings.ReplaceAll(pubKey, "\n", "\\n") + `"}}}`)

	if err := e.st.WriteTx(context.Background(), func(q store.Q) error {
		if err := q.CreateUser(context.Background(), withKey); err != nil {
			return err
		}
		if err := q.CreateUser(context.Background(), noKey); err != nil {
			return err
		}
		it := &model.Item{ID: model.NewID(), UserID: withKey.ID, Name: "info.json",
			Content: info, ContentSize: int64(len(info)), CreatedTime: 1, UpdatedTime: 1}
		if err := q.CreateItem(context.Background(), it); err != nil {
			return err
		}
		_, err := q.CreateUserItem(context.Background(), withKey.ID, it.ID, 1)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	var resp struct {
		ID        string `json:"id"`
		KeySize   int    `json:"keySize"`
		PublicKey string `json:"publicKey"`
	}
	if status := e.requestJSON(t, "GET", "/api/users/withkey@test.local/public_key", nil, &resp); status != 200 {
		t.Fatalf("public_key status %d", status)
	}
	// The "id" must be the ppk's own id, not withKey.ID (the account id) -
	// the client stamps this into the sealed master-key JSON as ppkId, and
	// the recipient's client refuses to unseal on a mismatch.
	if resp.ID != ppkID {
		t.Fatalf("id = %q, want ppk id %q (not account id %q)", resp.ID, ppkID, withKey.ID)
	}
	if resp.KeySize != 2048 {
		t.Fatalf("keySize = %d, want 2048", resp.KeySize)
	}
	if resp.PublicKey != pubKey {
		t.Fatalf("publicKey = %q, want %q", resp.PublicKey, pubKey)
	}

	// User with no info.json/ppk: empty best-effort fields, still 200.
	var empty struct {
		ID        string `json:"id"`
		KeySize   int    `json:"keySize"`
		PublicKey string `json:"publicKey"`
	}
	if status := e.requestJSON(t, "GET", "/api/users/nokey@test.local/public_key", nil, &empty); status != 200 {
		t.Fatalf("public_key (no key) status %d", status)
	}
	if empty.ID != "" || empty.KeySize != 0 || empty.PublicKey != "" {
		t.Fatalf("expected empty ppk fields, got %+v", empty)
	}

	// Unknown email 404s.
	status, _, _ := e.request(t, "GET", "/api/users/nobody@nowhere.invalid/public_key", "", nil, nil)
	if status != 404 {
		t.Fatalf("unknown email status = %d, want 404", status)
	}
}
