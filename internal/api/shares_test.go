package api

import (
	"context"
	"strings"
	"testing"
	"time"

	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/store"
	"golang.org/x/crypto/bcrypt"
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
// with no ppk gets today's empty best-effort fields; an unknown email returns
// the same empty 200 (anti-enumeration).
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

	// Unknown email returns the same empty body as a known user without a
	// ppk (anti-enumeration; matches the web recipient-key path).
	var nobody struct {
		ID        string `json:"id"`
		KeySize   int    `json:"keySize"`
		PublicKey string `json:"publicKey"`
	}
	if status := e.requestJSON(t, "GET", "/api/users/nobody@nowhere.invalid/public_key", nil, &nobody); status != 200 {
		t.Fatalf("unknown email status = %d, want 200 empty", status)
	}
	if nobody.ID != "" || nobody.PublicKey != "" {
		t.Fatalf("unknown email must look like no-key, got %+v", nobody)
	}
}

// TestSharesListIncludesParticipated pins the participated half of
// GET /api/shares: real clients run a share-consistency check that treats a
// local shared folder whose share is missing from this list as orphaned and
// "leaves" it — deleting the folder locally AND remotely. The list must
// therefore contain, besides the requester's owned shares, every folder share
// the requester has ACCEPTED (with the share's owner as its user object), and
// must not contain merely-invited (waiting) ones.
func TestSharesListIncludesParticipated(t *testing.T) {
	e := newTestEnv(t)

	// Owner (the env's default user) shares a folder.
	folderID := strings.Repeat("a2", 16)
	if status, body, _ := e.request(t, "PUT", "/api/items/root:/"+folderID+".md:/content",
		"application/octet-stream", serializedFolder(folderID, "Team", time.Now()), nil); status != 200 {
		t.Fatalf("create folder: %d %s", status, body)
	}
	var share shareRespJSON
	if status := e.requestJSON(t, "POST", "/api/shares",
		map[string]string{"folder_id": folderID}, &share); status != 200 {
		t.Fatalf("share create status %d", status)
	}

	// Second account, logged in over the same API.
	hash, _ := bcrypt.GenerateFromPassword([]byte(testPassword), bcrypt.MinCost)
	now := time.Now().UnixMilli()
	recipient := &model.User{ID: model.NewID(), Email: "recipient@test.local",
		PasswordHash: string(hash), Enabled: true, CreatedTime: now, UpdatedTime: now}
	if err := e.st.WriteTx(context.Background(), func(q store.Q) error {
		return q.CreateUser(context.Background(), recipient)
	}); err != nil {
		t.Fatal(err)
	}
	ownerSession := e.session
	e.session = ""
	var sess struct {
		ID string `json:"id"`
	}
	if status := e.requestJSON(t, "POST", "/api/sessions",
		map[string]string{"email": recipient.Email, "password": testPassword}, &sess); status != 200 || sess.ID == "" {
		t.Fatalf("recipient login failed: %d %+v", status, sess)
	}
	recipientSession := sess.ID
	e.session = ownerSession

	// Invite the recipient.
	var invite struct {
		ID string `json:"id"`
	}
	if status := e.requestJSON(t, "POST", "/api/shares/"+share.ID+"/users",
		map[string]string{"email": recipient.Email}, &invite); status != 200 || invite.ID == "" {
		t.Fatalf("invite failed: %d %+v", status, invite)
	}

	type listShareJSON struct {
		shareRespJSON
		User *struct {
			ID    string `json:"id"`
			Email string `json:"email"`
		} `json:"user"`
	}
	listShares := func() []listShareJSON {
		t.Helper()
		var list struct {
			Items []listShareJSON `json:"items"`
		}
		if status := e.requestJSON(t, "GET", "/api/shares", nil, &list); status != 200 {
			t.Fatalf("list status %d", status)
		}
		return list.Items
	}
	find := func(items []listShareJSON, id string) *listShareJSON {
		for i := range items {
			if items[i].ID == id {
				return &items[i]
			}
		}
		return nil
	}

	// Waiting invitation: NOT listed for the recipient yet.
	e.session = recipientSession
	if got := find(listShares(), share.ID); got != nil {
		t.Fatalf("waiting share must not be listed for the recipient, got %+v", got)
	}

	// Accept, then the share must be listed — attributed to the OWNER.
	if status := e.requestJSON(t, "PATCH", "/api/share_users/"+invite.ID,
		map[string]int{"status": int(model.ShareAccepted)}, nil); status != 200 {
		t.Fatalf("accept failed: %d", status)
	}
	got := find(listShares(), share.ID)
	if got == nil {
		t.Fatal("accepted share missing from recipient's GET /api/shares — clients would leave and remote-delete the folder")
	}
	if got.FolderID != folderID {
		t.Fatalf("listed folder_id = %q, want %q", got.FolderID, folderID)
	}
	if got.User == nil || got.User.ID != e.userID || got.User.Email != testEmail {
		t.Fatalf("listed share's user must be the owner, got %+v", got.User)
	}

	// Owner still sees exactly one entry for the share (no duplicate from the
	// participated half).
	e.session = ownerSession
	items := listShares()
	count := 0
	for i := range items {
		if items[i].ID == share.ID {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("owner's list has %d entries for the share, want 1", count)
	}
}

// TestShareUserAddInviteNotifier: an invite through the sync API fires the
// service-layer invite notifier exactly once. The recorder here is deliberately
// synchronous — that is the service's contract; backgrounding (and the SMTP
// gate) belongs to the web handler's wrapper, not to this layer.
func TestShareUserAddInviteNotifier(t *testing.T) {
	e := newTestEnv(t)

	folderID := strings.Repeat("c3", 16)
	if status, body, _ := e.request(t, "PUT", "/api/items/root:/"+folderID+".md:/content",
		"application/octet-stream", serializedFolder(folderID, "Team", time.Now()), nil); status != 200 {
		t.Fatalf("create folder: %d %s", status, body)
	}
	var share shareRespJSON
	if status := e.requestJSON(t, "POST", "/api/shares",
		map[string]string{"folder_id": folderID}, &share); status != 200 {
		t.Fatalf("share create status %d", status)
	}

	hash, _ := bcrypt.GenerateFromPassword([]byte(testPassword), bcrypt.MinCost)
	now := time.Now().UnixMilli()
	recipient := &model.User{ID: model.NewID(), Email: "notify-me@test.local",
		PasswordHash: string(hash), Enabled: true, CreatedTime: now, UpdatedTime: now}
	if err := e.st.WriteTx(context.Background(), func(q store.Q) error {
		return q.CreateUser(context.Background(), recipient)
	}); err != nil {
		t.Fatal(err)
	}

	type call struct{ shareID, recipientEmail, inviterEmail string }
	var calls []call
	e.api.Shares().SetInviteNotifier(func(shareID, recipientEmail, inviterEmail string) {
		calls = append(calls, call{shareID, recipientEmail, inviterEmail})
	})

	var invite struct {
		ID string `json:"id"`
	}
	if status := e.requestJSON(t, "POST", "/api/shares/"+share.ID+"/users",
		map[string]string{"email": recipient.Email}, &invite); status != 200 || invite.ID == "" {
		t.Fatalf("invite failed: %d %+v", status, invite)
	}
	if len(calls) != 1 {
		t.Fatalf("notifier called %d times, want 1", len(calls))
	}
	if got, want := calls[0], (call{share.ID, recipient.Email, testEmail}); got != want {
		t.Fatalf("notifier args = %+v, want %+v", got, want)
	}
}

// TestShareUserAddUnknownEmail404: inviting an email with no account must keep
// answering 404 on the sync API (wire invariant) even though the service now
// reports the more specific unknown-recipient error for the web UI.
func TestShareUserAddUnknownEmail404(t *testing.T) {
	e := newTestEnv(t)
	folderID := strings.Repeat("a1", 16)
	status, body, _ := e.request(t, "PUT", "/api/items/root:/"+folderID+".md:/content",
		"application/octet-stream", serializedFolder(folderID, "Team", time.Now()), nil)
	if status != 200 {
		t.Fatalf("create folder: %d %s", status, body)
	}

	var share shareRespJSON
	if status := e.requestJSON(t, "POST", "/api/shares",
		map[string]string{"folder_id": folderID}, &share); status != 200 {
		t.Fatalf("share create status %d", status)
	}

	if status := e.requestJSON(t, "POST", "/api/shares/"+share.ID+"/users",
		map[string]string{"email": "ghost@nowhere.example"}, nil); status != 404 {
		t.Fatalf("unknown-email invite status = %d, want 404", status)
	}
}
