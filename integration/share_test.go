//go:build integration

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"curtisanalytical.com/noplin/internal/db"
	"curtisanalytical.com/noplin/internal/model"
)

// This file drives the folder-sharing and note-publishing HTTP API
// end-to-end against a real running noplin server and two real `joplin` CLI
// clients acting as userA (owner) and userB (recipient).
//
// The Joplin desktop/mobile client normally initiates a folder share by
// itself: it creates the share, then re-uploads every item in the shared
// folder with a `share_id: <id>` line in the item's serialized props tail,
// which is what actually grants the recipient access once accepted. The
// `joplin` CLI used by this harness has no share commands of its own (its
// sharing support is wired for Joplin Cloud's own flow), so these tests
// drive the /api/shares and /api/share_users endpoints directly over HTTP
// as userA/userB, and simulate the client's share_id cascade step with a
// direct write to the server's SQLite database — see
// simulateShareIDCascade below for exactly what that does and why it's
// sufficient (and faithful) without needing a full client re-implementation.

// shareJSON mirrors internal/api/shares.go's shareJSON wire type.
type shareJSON struct {
	ID          string          `json:"id"`
	Type        model.ShareType `json:"type"`
	FolderID    string          `json:"folder_id"`
	NoteID      string          `json:"note_id"`
	MasterKeyID string          `json:"master_key_id"`
}

// incomingInvitationJSON mirrors one entry of GET /api/share_users.
type incomingInvitationJSON struct {
	ID       string `json:"id"`
	Status   int    `json:"status"`
	CanWrite bool   `json:"can_write"`
	Share    struct {
		ID       string `json:"id"`
		FolderID string `json:"folder_id"`
		Type     int    `json:"type"`
	} `json:"share"`
}

type incomingInvitationsPage struct {
	Items []incomingInvitationJSON `json:"items"`
}

// apiErrorBody mirrors internal/api/errors.go's errorBody wire type: a
// top-level {"error": "<message>", "code": "<code>"} object, NOT a nested
// {"error": {"code": ...}} shape.
type apiErrorBody struct {
	Error string `json:"error"`
	Code  string `json:"code"`
}

// itemRow is a (server item id, jop id, item name) triple looked up directly
// from the server's SQLite database, everything a test needs to address the
// item over both SQL and the /api/items HTTP surface.
type itemRow struct {
	ID    string // items.id (server-generated storage id)
	JopID string // items.jop_id (the Joplin item's own 32-hex id; items.name is "<JopID>.md")
	Name  string // items.name
}

// userIDByEmail looks up a server user id by email via direct SQL.
func userIDByEmail(t *testing.T, d *db.DB, email string) string {
	t.Helper()
	var id string
	if err := d.Reader.QueryRowContext(context.Background(),
		`SELECT id FROM users WHERE email = ?`, email).Scan(&id); err != nil {
		t.Fatalf("lookup user id for %s: %v", email, err)
	}
	return id
}

// findItemByTitle locates the (single) item of jopType owned by userID whose
// serialized content contains titleSubstring (its note/notebook title),
// looked up directly via SQL. Matching on title text rather than "most
// recently created" keeps this unambiguous even once a test has created
// several notebooks/notes for the same user.
func findItemByTitle(t *testing.T, d *db.DB, userID string, jopType int, titleSubstring string) itemRow {
	t.Helper()
	var row itemRow
	// content is a BLOB column; SQLite's LIKE only matches TEXT-affinity
	// values, so an explicit CAST is required for it to match against the
	// serialized item bytes stored there.
	err := d.Reader.QueryRowContext(context.Background(),
		`SELECT id, jop_id, name FROM items
		 WHERE user_id = ? AND jop_type = ? AND CAST(content AS TEXT) LIKE ?
		 ORDER BY created_time DESC LIMIT 1`,
		userID, jopType, "%"+titleSubstring+"%").Scan(&row.ID, &row.JopID, &row.Name)
	if err != nil {
		rows, qerr := d.Reader.QueryContext(context.Background(),
			`SELECT name, jop_type, CAST(content AS TEXT) FROM items WHERE user_id = ? ORDER BY created_time`, userID)
		if qerr == nil {
			defer rows.Close()
			t.Logf("all items for user %s (looking for jopType=%d title %q):", userID, jopType, titleSubstring)
			for rows.Next() {
				var name string
				var jt int
				var content string
				if rows.Scan(&name, &jt, &content) == nil {
					if len(content) > 80 {
						content = content[:80]
					}
					t.Logf("  name=%s jop_type=%d content=%q", name, jt, content)
				}
			}
		}
		t.Fatalf("find item titled %q (user=%s type=%d): %v", titleSubstring, userID, jopType, err)
	}
	return row
}

// simulateShareIDCascade simulates what a real Joplin desktop client does
// immediately after creating a folder share: it stamps share_id onto every
// item in the shared folder (the folder itself and every note/resource in
// it) and re-uploads them, which is what makes those items visible to
// Shares.Respond's synchronous accept-time grant (it only grants access to
// items that already carry items.jop_share_id = shareID at the moment the
// invitee accepts - see internal/service/shares.go's grantShareItems, which
// reads via ItemMetasByShareID directly against the live items table).
//
// Since this test drives the share API directly instead of a real client,
// it performs the equivalent of that re-upload with two direct writes per
// item against the server's SQLite database:
//
//  1. UPDATE items SET jop_share_id = <shareID> WHERE id = <item>
//     This is the actual state change a client's re-upload would produce.
//     grantShareItems (called synchronously from the accept endpoint) reads
//     this column directly, so this write alone is enough for acceptance to
//     grant userB access with no reconciler wait.
//
//  2. INSERT INTO changes (..., type=ChangeUpdate, previous_share_id=”, ...)
//     attributed to the owner. A real client re-upload goes through
//     Items.Save, which records exactly this kind of change row (and nudges
//     the reconciler) as a side effect of the content PUT. This bypass
//     doesn't affect the accept-time grant (which never reads the changes
//     table), but it keeps the owner's own delta/change history consistent
//     with the mutation, and gives the reconciler's periodic
//     checkForMissingUserItems repair pass and ChangesAfterGlobal walk a
//     row to see, exactly as they would after a real client write.
func simulateShareIDCascade(t *testing.T, d *db.DB, ownerID, shareID string, items ...itemRow) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UnixMilli()
	for _, it := range items {
		if _, err := d.Writer.ExecContext(ctx,
			`UPDATE items SET jop_share_id = ?, updated_time = ? WHERE id = ?`,
			shareID, now, it.ID); err != nil {
			t.Fatalf("cascade jop_share_id onto item %s (%s): %v", it.ID, it.Name, err)
		}
		if _, err := d.Writer.ExecContext(ctx,
			`INSERT INTO changes (id, user_id, item_id, item_name, type, previous_share_id, created_time)
			 VALUES (?,?,?,?,?,?,?)`,
			model.NewID(), ownerID, it.ID, it.Name, model.ChangeUpdate, "", now); err != nil {
			t.Fatalf("record cascade change row for item %s (%s): %v", it.ID, it.Name, err)
		}
	}
}

// findIncomingInvitation polls GET /api/share_users as the recipient
// (session) until an invitation for shareID appears, and returns its id.
func findIncomingInvitation(t *testing.T, h *Harness, session, shareID string) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		status, body := apiCall(t, h, session, "GET", "/api/share_users", nil)
		if status != 200 {
			t.Fatalf("GET /api/share_users: %d %s", status, body)
		}
		var page incomingInvitationsPage
		if err := json.Unmarshal(body, &page); err != nil {
			t.Fatalf("decode /api/share_users: %v\n%s", err, body)
		}
		for _, inv := range page.Items {
			if inv.Share.ID == shareID {
				return inv.ID
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("invitation for share %s never appeared in /api/share_users (last body: %s)", shareID, body)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// apiCallRaw is like apiCall but sends a raw byte body with
// application/octet-stream content-type, for the /api/items/.../content
// endpoints (which take serialized Joplin item bytes, not JSON).
func apiCallRaw(t *testing.T, h *Harness, session, method, path string, body []byte) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, h.BaseURL+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-API-AUTH", session)
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw := new(bytes.Buffer)
	raw.ReadFrom(resp.Body)
	return resp.StatusCode, raw.Bytes()
}

// serializedNoteBody builds the raw serialized-item bytes for a Joplin note,
// in the same shape internal/api/api_test.go's serializedNote helper uses.
func serializedNoteBody(id, parentID, title, body string, updated time.Time) []byte {
	ts := updated.UTC().Format("2006-01-02T15:04:05.000Z")
	return []byte(title + "\n\n" + body + "\n\n" +
		"id: " + id + "\n" +
		"parent_id: " + parentID + "\n" +
		"created_time: " + ts + "\n" +
		"updated_time: " + ts + "\n" +
		"type_: 1")
}

// serializedFolderBody builds the raw serialized-item bytes for a Joplin
// notebook (folder): same shape as a note but with no body block and
// type_: 2. Used to create the read-only-share notebook directly over HTTP
// (reusing an already-authenticated session) instead of via another
// `joplin mkbook`+`sync` round trip - see the comment above the read-only
// section of TestFolderShareTwoUsers for why that matters here.
func serializedFolderBody(id, parentID, title string, updated time.Time) []byte {
	ts := updated.UTC().Format("2006-01-02T15:04:05.000Z")
	return []byte(title + "\n\n" +
		"id: " + id + "\n" +
		"parent_id: " + parentID + "\n" +
		"created_time: " + ts + "\n" +
		"updated_time: " + ts + "\n" +
		"type_: 2")
}

// putItem uploads a serialized item's content as owner (via session) and
// fails the test unless the server accepts it (200).
func putItem(t *testing.T, h *Harness, session, jopID string, content []byte) {
	t.Helper()
	status, body := apiCallRaw(t, h, session, "PUT", "/api/items/root:/"+jopID+".md:/content", content)
	if status != 200 {
		t.Fatalf("PUT item %s: %d %s", jopID, status, body)
	}
}

// findItemByName locates an item by its exact server-side name ("<jopID>.md"),
// for items this test created directly over HTTP (so the jop id, and hence
// the name, is already known - no title search needed).
func findItemByName(t *testing.T, d *db.DB, userID, name string) itemRow {
	t.Helper()
	var row itemRow
	err := d.Reader.QueryRowContext(context.Background(),
		`SELECT id, jop_id, name FROM items WHERE user_id = ? AND name = ?`, userID, name).Scan(&row.ID, &row.JopID, &row.Name)
	if err != nil {
		t.Fatalf("find item named %q (user=%s): %v", name, userID, err)
	}
	return row
}

// syncAndAssertVisible runs exactly one sync on c and asserts notebook/note
// both show up with the given body. It is deliberately not a retry/poll
// loop: accepting an invitation grants access synchronously (see
// simulateShareIDCascade's doc comment - Shares.Respond's grantShareItems
// runs inside the accept call itself, reading items.jop_share_id directly),
// so a freshly-accepted recipient's very next sync is expected to see the
// shared items on the first attempt. Retrying here would also be
// counterproductive: the server's login rate limiter (internal/api/limiter.go)
// caps POST /api/sessions to 10 attempts per IP per 15 minutes, and every
// `joplin sync` call is one login - a whole two-user test flow already uses
// most of that budget, so this helper spends exactly one.
func syncAndAssertVisible(t *testing.T, c *JoplinCLI, notebook, note, bodySubstring string) {
	t.Helper()
	mustSync(t, c, "sync to see "+notebook+"/"+note)
	mustRun(t, c, "use", notebook)
	out := mustRun(t, c, "cat", note)
	if !strings.Contains(out, bodySubstring) {
		t.Fatalf("recipient did not see %s/%s with body containing %q after accept + sync:\n%s",
			notebook, note, bodySubstring, out)
	}
}

// TestFolderShareTwoUsers drives a complete two-user folder share: userA
// creates a notebook, shares it read-write with userB, userB syncs and sees
// it and can edit it, then userA shares a second notebook read-only and a
// direct HTTP write by userB against it is rejected with isReadOnly, and
// finally userA unshares the first notebook and userB's next sync drops it.
func TestFolderShareTwoUsers(t *testing.T) {
	h := &Harness{}
	h.StartServer(t)
	const passwordA = "integration-pass-1"
	const passwordB = "integration-pass-2"
	h.CreateUser(t, "sharer-a@test.local", passwordA, false)
	h.CreateUser(t, "sharer-b@test.local", passwordB, false)

	a := NewClient(t, h.BaseURL, "sharer-a@test.local", passwordA)
	a.Configure(t)

	// Step 2: userA creates a notebook + note and pushes it to the server.
	mustRun(t, a, "mkbook", "Shared")
	mustRun(t, a, "use", "Shared")
	mustRun(t, a, "mknote", "Shared Note 1")
	mustRun(t, a, "set", "Shared Note 1", "body", "note body from userA")
	mustSync(t, a, "userA initial push")

	// Step 3: find the server-side item rows for the notebook and note.
	d := openServerDB(t, h)
	userAID := userIDByEmail(t, d, "sharer-a@test.local")
	userBID := userIDByEmail(t, d, "sharer-b@test.local")
	folder := findItemByTitle(t, d, userAID, model.JopFolder, "Shared")
	note := findItemByTitle(t, d, userAID, model.JopNote, "Shared Note 1")

	sessionA := apiSession(t, h, "sharer-a@test.local", passwordA)

	// Step 4: userA creates the folder share, then simulates the client's
	// share_id cascade onto the folder and its note (see
	// simulateShareIDCascade's doc comment for exactly what a real client
	// would have done here and why this substitutes for it faithfully).
	status, body := apiCall(t, h, sessionA, "POST", "/api/shares", map[string]any{"folder_id": folder.JopID})
	if status != 200 {
		t.Fatalf("POST /api/shares: %d %s", status, body)
	}
	var share shareJSON
	if err := json.Unmarshal(body, &share); err != nil {
		t.Fatalf("decode share: %v\n%s", err, body)
	}
	if share.Type != model.ShareFolder {
		t.Fatalf("expected folder share type %d, got %d", model.ShareFolder, share.Type)
	}
	simulateShareIDCascade(t, d, userAID, share.ID, folder, note)

	// Step 5: userA invites userB, read-write.
	status, body = apiCall(t, h, sessionA, "POST", "/api/shares/"+share.ID+"/users",
		map[string]any{"email": "sharer-b@test.local", "can_write": true})
	if status != 200 {
		t.Fatalf("POST /api/shares/%s/users: %d %s", share.ID, status, body)
	}

	// Step 6: userB sees and accepts the invitation.
	sessionB := apiSession(t, h, "sharer-b@test.local", passwordB)
	inviteID := findIncomingInvitation(t, h, sessionB, share.ID)
	status, body = apiCall(t, h, sessionB, "PATCH", "/api/share_users/"+inviteID, map[string]any{"status": model.ShareAccepted})
	if status != 200 {
		t.Fatalf("PATCH /api/share_users/%s (accept): %d %s", inviteID, status, body)
	}

	// Sanity: acceptance must have synchronously granted userB a user_items
	// row for both the folder and the note (this is what makes step 7 not
	// need to wait on the 5s reconciler tick at all).
	for _, it := range []itemRow{folder, note} {
		var count int
		if err := d.Reader.QueryRowContext(context.Background(),
			`SELECT count(*) FROM user_items WHERE user_id = ? AND item_id = ?`, userBID, it.ID).Scan(&count); err != nil {
			t.Fatalf("check user_items grant for %s: %v", it.Name, err)
		}
		if count != 1 {
			t.Fatalf("expected accept to synchronously grant userB access to item %s, found %d user_items rows", it.Name, count)
		}
	}

	// Step 7: userB, a fresh CLI profile, syncs and must see the notebook +
	// note.
	b := NewClient(t, h.BaseURL, "sharer-b@test.local", passwordB)
	b.Configure(t)
	syncAndAssertVisible(t, b, "Shared", "Shared Note 1", "note body from userA")

	// Step 8: read-write round trip - userB edits and pushes via the CLI;
	// userA's convergence is then checked with a direct authenticated HTTP
	// content fetch (GET .../content, reusing sessionA) rather than a third
	// `joplin sync` on client a. This is a deliberate budget trade-off, not
	// a shortcut around the assertion: the server's login rate limiter
	// (internal/api/limiter.go, max 10 POST /api/sessions per IP per 15
	// minutes) is shared across every login this whole test performs, and
	// empirically each `joplin sync` invocation logs in TWICE (confirmed by
	// counting POST /api/sessions in the server's access log across
	// isolated single-sync repros) - so a full two-user flow's worth of CLI
	// syncs alone is enough to exhaust it. The GET below hits the exact
	// same read path a real client's sync would use to fetch the note's
	// content, so it verifies the same server-side convergence a `cat`
	// after a third sync would, at zero extra login cost (it reuses the
	// already-authenticated sessionA).
	mustRun(t, b, "use", "Shared")
	mustRun(t, b, "set", "Shared Note 1", "body", "edited by userB")
	mustSync(t, b, "userB push edit")
	status, body = apiCallRaw(t, h, sessionA, "GET", "/api/items/root:/"+note.JopID+".md:/content", nil)
	if status != 200 {
		t.Fatalf("GET note content as userA after userB's edit: %d %s", status, body)
	}
	if !strings.Contains(string(body), "edited by userB") {
		t.Fatalf("userA did not converge to userB's edit; server-side content:\n%s", body)
	}

	// Step 9: read-only share of a second notebook. Its folder + note are
	// created directly over HTTP (reusing sessionA) rather than via another
	// `mkbook`/`mknote`/`sync` round trip, for the same login-budget reason
	// as step 8's convergence check above - and per the task brief, the
	// interesting assertion here is the HTTP-level 403 on a write attempt,
	// not a CLI-level read, so there's no loss of fidelity in doing so.
	folder2ID := model.NewID()
	note2ID := model.NewID()
	now := time.Now()
	putItem(t, h, sessionA, folder2ID, serializedFolderBody(folder2ID, "", "ReadOnlyBook", now))
	putItem(t, h, sessionA, note2ID, serializedNoteBody(note2ID, folder2ID, "RO Note", "read only content", now))
	folder2 := findItemByName(t, d, userAID, folder2ID+".md")
	note2 := findItemByName(t, d, userAID, note2ID+".md")

	status, body = apiCall(t, h, sessionA, "POST", "/api/shares", map[string]any{"folder_id": folder2.JopID})
	if status != 200 {
		t.Fatalf("POST /api/shares (RO folder): %d %s", status, body)
	}
	var share2 shareJSON
	if err := json.Unmarshal(body, &share2); err != nil {
		t.Fatalf("decode RO share: %v\n%s", err, body)
	}
	simulateShareIDCascade(t, d, userAID, share2.ID, folder2, note2)

	status, body = apiCall(t, h, sessionA, "POST", "/api/shares/"+share2.ID+"/users",
		map[string]any{"email": "sharer-b@test.local", "can_write": false})
	if status != 200 {
		t.Fatalf("POST /api/shares/%s/users (RO, can_write=false): %d %s", share2.ID, status, body)
	}

	inviteID2 := findIncomingInvitation(t, h, sessionB, share2.ID)
	status, body = apiCall(t, h, sessionB, "PATCH", "/api/share_users/"+inviteID2, map[string]any{"status": model.ShareAccepted})
	if status != 200 {
		t.Fatalf("PATCH /api/share_users/%s (accept RO): %d %s", inviteID2, status, body)
	}

	// Sanity: acceptance must have synchronously granted userB read access
	// to the RO folder + note too (same mechanism as the read-write share
	// above). This is checked directly against user_items rather than via
	// another `joplin sync` for the same login-budget reason noted above;
	// the read-only enforcement itself is exercised for real immediately
	// below, over HTTP, which is what the task cares about at this step.
	for _, it := range []itemRow{folder2, note2} {
		var count int
		if err := d.Reader.QueryRowContext(context.Background(),
			`SELECT count(*) FROM user_items WHERE user_id = ? AND item_id = ?`, userBID, it.ID).Scan(&count); err != nil {
			t.Fatalf("check user_items grant for %s: %v", it.Name, err)
		}
		if count != 1 {
			t.Fatalf("expected accept to synchronously grant userB access to item %s, found %d user_items rows", it.Name, count)
		}
	}

	// A direct HTTP write by userB (the read-only recipient) against the
	// RO note's content must be rejected with 403 isReadOnly. Driving the
	// CLI itself into attempting a rejected write is unreliable (the client
	// treats it as a sync failure it may retry/mask); asserting the
	// wire-level 403 directly is the faithful way to test server-side
	// enforcement.
	attempt := serializedNoteBody(note2.JopID, folder2.JopID, "RO Note", "userB tried to write this", time.Now())
	status, body = apiCallRaw(t, h, sessionB, "PUT", "/api/items/root:/"+note2.JopID+".md:/content", attempt)
	if status != http.StatusForbidden {
		t.Fatalf("expected 403 for read-only recipient's write, got %d: %s", status, body)
	}
	var apiErr apiErrorBody
	if err := json.Unmarshal(body, &apiErr); err != nil {
		t.Fatalf("decode 403 body: %v\n%s", err, body)
	}
	if apiErr.Code != "isReadOnly" {
		t.Fatalf("expected code %q, got %q (body=%s)", "isReadOnly", apiErr.Code, body)
	}

	// Step 10: userA unshares the read-write notebook; userB's next sync
	// must drop it.
	status, body = apiCall(t, h, sessionA, "DELETE", "/api/shares/"+share.ID, nil)
	if status != 200 {
		t.Fatalf("DELETE /api/shares/%s: %d %s", share.ID, status, body)
	}
	mustSync(t, b, "userB pull unshare")
	lsOut := mustRun(t, b, "ls", "-l", "/")
	// The unshared notebook's name is "Shared"; the still-owned one is
	// "ReadOnlyBook" (an unrelated string). Match on an exact trimmed line
	// rather than a bare substring so this can't be fooled by "ReadOnlyBook"
	// or similar names containing "Shared" as a substring.
	for _, line := range strings.Split(lsOut, "\n") {
		if strings.TrimSpace(line) == "Shared" {
			t.Fatalf("unshared notebook %q still present after unshare + sync:\n%s", "Shared", lsOut)
		}
	}
	if !strings.Contains(lsOut, "ReadOnlyBook") {
		t.Fatalf("unrelated (still-owned, read-only-shared) notebook vanished after unshare:\n%s", lsOut)
	}
}

// TestPublishNoteHTTP: userA publishes a note as a public link and confirms
// GET /api/shares/{id} succeeds without any auth and reports the note's
// share metadata. The public HTML rendering at /shares/{id} is out of scope
// here (owned by a different piece of work); this only exercises the JSON
// API.
func TestPublishNoteHTTP(t *testing.T) {
	h, a := startWithUser(t, "publisher@test.local")

	mustRun(t, a, "mkbook", "PublishBook")
	mustRun(t, a, "use", "PublishBook")
	mustRun(t, a, "mknote", "Public Note")
	mustRun(t, a, "set", "Public Note", "body", "this note is public")
	mustSync(t, a, "userA push publish note")

	d := openServerDB(t, h)
	userID := userIDByEmail(t, d, "publisher@test.local")
	note := findItemByTitle(t, d, userID, model.JopNote, "Public Note")

	session := apiSession(t, h, "publisher@test.local", "integration-pass-1")
	status, body := apiCall(t, h, session, "POST", "/api/shares", map[string]any{"note_id": note.JopID})
	if status != 200 {
		t.Fatalf("POST /api/shares (note_id): %d %s", status, body)
	}
	var share shareJSON
	if err := json.Unmarshal(body, &share); err != nil {
		t.Fatalf("decode publish share: %v\n%s", err, body)
	}
	if share.Type != model.ShareNote {
		t.Fatalf("expected note share type %d, got %d", model.ShareNote, share.Type)
	}
	if share.NoteID != note.JopID {
		t.Fatalf("expected note_id %s, got %s", note.JopID, share.NoteID)
	}

	// GET /api/shares/{id} without any X-API-AUTH header must still succeed.
	resp, err := http.Get(h.BaseURL + "/api/shares/" + share.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw := new(bytes.Buffer)
	raw.ReadFrom(resp.Body)
	if resp.StatusCode != 200 {
		t.Fatalf("unauthenticated GET /api/shares/%s: %d %s", share.ID, resp.StatusCode, raw.Bytes())
	}
	var pub struct {
		ID     string          `json:"id"`
		Type   model.ShareType `json:"type"`
		NoteID string          `json:"note_id"`
	}
	if err := json.Unmarshal(raw.Bytes(), &pub); err != nil {
		t.Fatalf("decode public share metadata: %v\n%s", err, raw.Bytes())
	}
	if pub.ID != share.ID || pub.Type != model.ShareNote || pub.NoteID != note.JopID {
		t.Fatalf("unexpected public share metadata: %+v (raw=%s)", pub, raw.Bytes())
	}
}
