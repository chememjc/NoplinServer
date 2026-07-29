package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"curtisanalytical.com/noplin/internal/config"
	"curtisanalytical.com/noplin/internal/db"
	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/store"
	"curtisanalytical.com/noplin/internal/store/sqldb"
)

const (
	testEmail    = "sync@test.local"
	testPassword = "hunter22!"
)

type testEnv struct {
	srv     *httptest.Server
	api     *Server
	session string
	userID  string
	st      store.Store
}

func newTestEnv(t *testing.T) *testEnv {
	return newTestEnvWithConfig(t, nil)
}

// newTestEnvWithConfig builds a test env with an optional config mutation
// applied before the server is constructed.
func newTestEnvWithConfig(t *testing.T, mutate func(*config.Config)) *testEnv {
	t.Helper()
	d, err := db.OpenSQLite(filepath.Join(t.TempDir(), "test.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	st := sqldb.New(d)
	t.Cleanup(func() { st.Close() })

	hash, _ := bcrypt.GenerateFromPassword([]byte(testPassword), bcrypt.MinCost)
	now := time.Now().UnixMilli()
	user := &model.User{ID: model.NewID(), Email: testEmail, PasswordHash: string(hash),
		Enabled: true, CreatedTime: now, UpdatedTime: now}
	if err := st.WriteTx(context.Background(), func(q store.Q) error {
		return q.CreateUser(context.Background(), user)
	}); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.Env = "dev"
	if mutate != nil {
		mutate(&cfg)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	apiSrv := NewServer(cfg, st, logger, "test", nil)
	srv := httptest.NewServer(apiSrv.Handler())
	t.Cleanup(srv.Close)

	env := &testEnv{srv: srv, api: apiSrv, userID: user.ID, st: st}
	env.session = env.login(t)
	return env
}

// request performs an HTTP call with the session header and returns the
// status, raw body, and response headers.
func (e *testEnv) request(t *testing.T, method, path string, contentType string, body []byte, hdr map[string]string) (int, []byte, http.Header) {
	t.Helper()
	req, err := http.NewRequest(method, e.srv.URL+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if e.session != "" {
		req.Header.Set("X-API-AUTH", e.session)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := e.srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, got, resp.Header
}

func (e *testEnv) requestJSON(t *testing.T, method, path string, body any, out any) int {
	t.Helper()
	var raw []byte
	if body != nil {
		raw, _ = json.Marshal(body)
	}
	status, respBody, _ := e.request(t, method, path, "application/json", raw, nil)
	if out != nil && len(respBody) > 0 {
		if err := json.Unmarshal(respBody, out); err != nil {
			t.Fatalf("bad JSON response %q: %v", respBody, err)
		}
	}
	return status
}

func (e *testEnv) login(t *testing.T) string {
	t.Helper()
	saved := e.session
	e.session = ""
	var resp struct {
		ID     string `json:"id"`
		UserID string `json:"user_id"`
	}
	status := e.requestJSON(t, "POST", "/api/sessions",
		map[string]string{"email": testEmail, "password": testPassword}, &resp)
	e.session = saved
	if status != 200 || resp.ID == "" || resp.UserID != e.userID {
		t.Fatalf("login failed: status=%d resp=%+v", status, resp)
	}
	return resp.ID
}

// serializedNote builds a minimal valid serialized note.
func serializedNote(id, parentID, title, body string, updated time.Time) []byte {
	ts := updated.UTC().Format("2006-01-02T15:04:05.000Z")
	return []byte(title + "\n\n" + body + "\n\n" +
		"id: " + id + "\n" +
		"parent_id: " + parentID + "\n" +
		"created_time: " + ts + "\n" +
		"updated_time: " + ts + "\n" +
		"type_: 1")
}

func TestPingPublic(t *testing.T) {
	e := newTestEnv(t)
	e.session = ""
	var resp map[string]string
	if status := e.requestJSON(t, "GET", "/api/ping", nil, &resp); status != 200 {
		t.Fatalf("ping status %d", status)
	}
	if resp["status"] != "ok" {
		t.Fatalf("ping body %v", resp)
	}
}

func TestAuthRequired(t *testing.T) {
	e := newTestEnv(t)
	e.session = "bogus"
	status, body, _ := e.request(t, "GET", "/api/items/root:/info.json:", "", nil, nil)
	if status != 403 {
		t.Fatalf("invalid session must 403 (client re-login trigger), got %d %s", status, body)
	}
	var errResp struct {
		Error string `json:"error"`
	}
	json.Unmarshal(body, &errResp)
	if errResp.Error == "" {
		t.Fatalf("403 must carry an error message, got %s", body)
	}
}

func TestBadLogin(t *testing.T) {
	e := newTestEnv(t)
	e.session = ""
	status := e.requestJSON(t, "POST", "/api/sessions",
		map[string]string{"email": testEmail, "password": "wrong"}, nil)
	if status != 403 {
		t.Fatalf("bad password must 403, got %d", status)
	}
}

func TestVersionPrecondition(t *testing.T) {
	e := newTestEnv(t)
	status, _, _ := e.request(t, "GET", "/api/ping", "", nil, map[string]string{"X-API-MIN-VERSION": "2.6.0"})
	if status != 200 {
		t.Fatalf("2.6.0 must be accepted, got %d", status)
	}
	status, body, _ := e.request(t, "GET", "/api/ping", "", nil, map[string]string{"X-API-MIN-VERSION": "99.0.0"})
	if status != 412 {
		t.Fatalf("future min version must 412, got %d %s", status, body)
	}
}

func TestItemRoundTripBothAddressForms(t *testing.T) {
	e := newTestEnv(t)
	id := strings.Repeat("ab", 16)
	content := serializedNote(id, strings.Repeat("cd", 16), "Test Note", "Body line 1\n\nBody line 2", time.Now())

	// Upload via path form with raw octet-stream body: this is exactly what
	// real clients send.
	status, body, _ := e.request(t, "PUT", "/api/items/root:/"+id+".md:/content",
		"application/octet-stream", content, nil)
	if status != 200 {
		t.Fatalf("PUT status %d: %s", status, body)
	}
	var saved struct {
		ID          string `json:"id"`
		Name        string `json:"name"`
		UpdatedTime int64  `json:"updated_time"`
		CreatedTime int64  `json:"created_time"`
	}
	json.Unmarshal(body, &saved)
	if saved.Name != id+".md" || saved.ID == "" || saved.UpdatedTime == 0 {
		t.Fatalf("PUT response missing fields: %s", body)
	}

	// Stat via both address forms.
	for _, path := range []string{"/api/items/" + id + ".md", "/api/items/root:/" + id + ".md:"} {
		status, body, _ = e.request(t, "GET", path, "", nil, nil)
		if status != 200 {
			t.Fatalf("stat %s status %d: %s", path, status, body)
		}
	}

	// Content must round-trip byte-exact.
	status, got, hdr := e.request(t, "GET", "/api/items/root:/"+id+".md:/content", "", nil, nil)
	if status != 200 || !bytes.Equal(got, content) {
		t.Fatalf("content not byte-identical: status=%d got %d bytes want %d", status, len(got), len(content))
	}
	if hdr.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal("content responses must set nosniff")
	}

	// Raw blob names (resources) are stored opaquely.
	blob := []byte{0x00, 0x01, 0xFF, 0xFE}
	status, body, _ = e.request(t, "PUT", "/api/items/root:/.resource/"+id+":/content",
		"application/octet-stream", blob, nil)
	if status != 200 {
		t.Fatalf("resource PUT status %d: %s", status, body)
	}
	_, got, _ = e.request(t, "GET", "/api/items/root:/.resource/"+id+":/content", "", nil, nil)
	if !bytes.Equal(got, blob) {
		t.Fatal("resource blob not byte-identical")
	}
}

func TestStatMissing404AndDeleteMissingNoop(t *testing.T) {
	e := newTestEnv(t)
	status, body, _ := e.request(t, "GET", "/api/items/root:/info.json:", "", nil, nil)
	if status != 404 {
		t.Fatalf("missing info.json must 404 (fresh-target signal), got %d %s", status, body)
	}
	status, _, _ = e.request(t, "DELETE", "/api/items/root:/"+strings.Repeat("ee", 16)+".md:", "", nil, nil)
	if status != 200 {
		t.Fatalf("delete of missing item must be 200 no-op, got %d", status)
	}
}

func TestMalformedItemRejected(t *testing.T) {
	e := newTestEnv(t)
	name := strings.Repeat("ab", 16) + ".md"

	status, _, _ := e.request(t, "PUT", "/api/items/root:/"+name+":/content",
		"application/octet-stream", []byte("no props here at all"), nil)
	if status != 422 {
		t.Fatalf("malformed item must 422, got %d", status)
	}

	nullByte := serializedNote(strings.Repeat("ab", 16), "", "t", "b", time.Now())
	nullByte = append(nullByte, 0x00)
	status, _, _ = e.request(t, "PUT", "/api/items/root:/"+name+":/content",
		"application/octet-stream", nullByte, nil)
	if status != 422 {
		t.Fatalf("null byte must 422, got %d", status)
	}
}

func TestDeltaLifecycle(t *testing.T) {
	e := newTestEnv(t)

	type deltaResp struct {
		Items []struct {
			ID             string `json:"id"`
			ItemName       string `json:"item_name"`
			Type           int    `json:"type"`
			UpdatedTime    int64  `json:"updated_time"`
			JopUpdatedTime int64  `json:"jop_updated_time"`
		} `json:"items"`
		Cursor  string `json:"cursor"`
		HasMore bool   `json:"has_more"`
	}

	// Empty target: empty page, empty cursor echo.
	var page deltaResp
	if status := e.requestJSON(t, "GET", "/api/items/root:/:/delta", nil, &page); status != 200 {
		t.Fatalf("delta status %d", status)
	}
	if len(page.Items) != 0 || page.HasMore {
		t.Fatalf("fresh delta should be empty: %+v", page)
	}

	// Create 3 items, update 1, delete 1.
	ids := []string{strings.Repeat("aa", 16), strings.Repeat("bb", 16), strings.Repeat("cc", 16)}
	for _, id := range ids {
		content := serializedNote(id, "", "n-"+id[:4], "body", time.Now())
		if status, body, _ := e.request(t, "PUT", "/api/items/root:/"+id+".md:/content",
			"application/octet-stream", content, nil); status != 200 {
			t.Fatalf("PUT %s: %d %s", id, status, body)
		}
	}
	e.request(t, "PUT", "/api/items/root:/"+ids[0]+".md:/content",
		"application/octet-stream", serializedNote(ids[0], "", "updated", "body2", time.Now()), nil)
	e.request(t, "DELETE", "/api/items/root:/"+ids[2]+".md:", "", nil, nil)

	// Full read from empty cursor: expect creates for aa & bb (compressed
	// create+update = create) and create+delete for cc compressed to delete.
	page = deltaResp{}
	e.requestJSON(t, "GET", "/api/items/root:/:/delta", nil, &page)
	types := map[string]int{}
	for _, it := range page.Items {
		types[it.ItemName] = it.Type
	}
	if types[ids[0]+".md"] != 1 || types[ids[1]+".md"] != 1 {
		t.Fatalf("expected creates after compression, got %v", types)
	}
	if types[ids[2]+".md"] != 3 {
		t.Fatalf("create+delete must compress to delete, got %v", types)
	}
	if page.Cursor == "" {
		t.Fatal("delta must return a cursor")
	}
	for _, it := range page.Items {
		if it.Type != 3 && it.JopUpdatedTime == 0 {
			t.Fatalf("non-delete delta items must carry jop_updated_time: %+v", it)
		}
	}

	// Cursor resume: nothing new.
	var page2 deltaResp
	e.requestJSON(t, "GET", "/api/items/root:/:/delta?cursor="+page.Cursor, nil, &page2)
	if len(page2.Items) != 0 || page2.Cursor != page.Cursor {
		t.Fatalf("empty page must echo cursor: %+v", page2)
	}

	// New change appears after the cursor.
	newID := strings.Repeat("dd", 16)
	e.request(t, "PUT", "/api/items/root:/"+newID+".md:/content",
		"application/octet-stream", serializedNote(newID, "", "late", "b", time.Now()), nil)
	var page3 deltaResp
	e.requestJSON(t, "GET", "/api/items/root:/:/delta?cursor="+page.Cursor, nil, &page3)
	if len(page3.Items) != 1 || page3.Items[0].ItemName != newID+".md" {
		t.Fatalf("cursor resume wrong: %+v", page3)
	}

	// Pagination with limit=1 walks all changes without loss.
	seen := map[string]bool{}
	cursor := ""
	for i := 0; i < 20; i++ {
		var p deltaResp
		url := "/api/items/root:/:/delta?limit=1"
		if cursor != "" {
			url += "&cursor=" + cursor
		}
		e.requestJSON(t, "GET", url, nil, &p)
		for _, it := range p.Items {
			seen[it.ItemName] = true
		}
		cursor = p.Cursor
		if !p.HasMore && len(p.Items) == 0 {
			break
		}
	}
	for _, id := range []string{ids[0], ids[1], ids[2], newID} {
		if !seen[id+".md"] {
			t.Fatalf("paged delta missed %s: %v", id, seen)
		}
	}

	// Bogus cursor: 400 + code resyncRequired.
	status, body, _ := e.request(t, "GET", "/api/items/root:/:/delta?cursor=doesnotexist", "", nil, nil)
	var errResp struct {
		Error string `json:"error"`
		Code  string `json:"code"`
	}
	json.Unmarshal(body, &errResp)
	if status != 400 || errResp.Code != "resyncRequired" {
		t.Fatalf("bogus cursor must be 400/resyncRequired, got %d %s", status, body)
	}
}

// TestDeltaWithItemsWire asserts the delta-with-items wire contract end to
// end: with the feature on (the default) every entry carries a jopItem key —
// an unserialized object for jop items, null for deletes — and with it off
// the key is absent everywhere (its presence is the client's mode switch).
func TestDeltaWithItemsWire(t *testing.T) {
	run := func(t *testing.T, e *testEnv, wantKey bool) {
		id := strings.Repeat("aa", 16)
		content := serializedNote(id, "", "wired title", "wired body", time.Now())
		if status, body, _ := e.request(t, "PUT", "/api/items/root:/"+id+".md:/content",
			"application/octet-stream", content, nil); status != 200 {
			t.Fatalf("PUT: %d %s", status, body)
		}
		delID := strings.Repeat("bb", 16)
		e.request(t, "PUT", "/api/items/root:/"+delID+".md:/content",
			"application/octet-stream", serializedNote(delID, "", "gone", "soon", time.Now()), nil)
		e.request(t, "DELETE", "/api/items/root:/"+delID+".md:", "", nil, nil)

		status, body, _ := e.request(t, "GET", "/api/items/root:/:/delta", "", nil, nil)
		if status != 200 {
			t.Fatalf("delta status %d", status)
		}
		var page struct {
			Items []map[string]json.RawMessage `json:"items"`
		}
		if err := json.Unmarshal(body, &page); err != nil {
			t.Fatal(err)
		}
		if len(page.Items) != 2 {
			t.Fatalf("want 2 entries, got %d: %s", len(page.Items), body)
		}
		for _, obj := range page.Items {
			raw, present := obj["jopItem"]
			if present != wantKey {
				t.Fatalf("jopItem presence = %v, want %v (%s)", present, wantKey, body)
			}
			if !wantKey {
				continue
			}
			var name string
			_ = json.Unmarshal(obj["item_name"], &name)
			var typ int
			_ = json.Unmarshal(obj["type"], &typ)
			if typ == 3 {
				if string(raw) != "null" {
					t.Fatalf("delete entry jopItem must be null: %s", raw)
				}
				continue
			}
			var jop map[string]any
			if err := json.Unmarshal(raw, &jop); err != nil {
				t.Fatalf("jopItem not an object: %v", err)
			}
			if jop["title"] != "wired title" || jop["body"] != "wired body" || jop["id"] != id {
				t.Fatalf("jopItem content wrong: %v", jop)
			}
			if _, isNum := jop["updated_time"].(float64); !isNum {
				t.Fatalf("updated_time must be a number: %#v", jop["updated_time"])
			}
		}
	}

	t.Run("on by default", func(t *testing.T) {
		run(t, newTestEnv(t), true)
	})
	t.Run("config off", func(t *testing.T) {
		e := newTestEnvWithConfig(t, func(c *config.Config) { c.Features.DeltaWithItems = false })
		run(t, e, false)
	})
}

func TestLockProtocol(t *testing.T) {
	e := newTestEnv(t)

	acquire := func(typ, clientType int, clientID string) (int, map[string]any) {
		var resp map[string]any
		status := e.requestJSON(t, "POST", "/api/locks",
			map[string]any{"type": typ, "clientType": clientType, "clientId": clientID}, &resp)
		return status, resp
	}

	// Sync lock acquisition returns camelCase lock JSON.
	status, lock := acquire(1, 1, "desktop-1")
	if status != 200 {
		t.Fatalf("sync lock: %d %v", status, lock)
	}
	for _, key := range []string{"id", "type", "clientType", "clientId", "updatedTime"} {
		if _, ok := lock[key]; !ok {
			t.Fatalf("lock JSON must use camelCase key %q: %v", key, lock)
		}
	}

	// Second client's sync lock coexists.
	if status, _ := acquire(1, 3, "cli-1"); status != 200 {
		t.Fatalf("parallel sync locks must coexist, got %d", status)
	}

	// Exclusive lock blocked by other clients' sync locks: 409 hasSyncLock.
	status, resp := acquire(2, 1, "desktop-2")
	if status != 409 || resp["code"] != "hasSyncLock" {
		t.Fatalf("exclusive vs sync must be 409/hasSyncLock, got %d %v", status, resp)
	}

	// Release both sync locks; exclusive then succeeds.
	if status := e.requestJSON(t, "DELETE", "/api/locks/1_1_desktop-1", nil, nil); status != 200 {
		t.Fatalf("release: %d", status)
	}
	e.requestJSON(t, "DELETE", "/api/locks/1_3_cli-1", nil, nil)
	if status, resp = acquire(2, 1, "desktop-2"); status != 200 {
		t.Fatalf("exclusive after releases: %d %v", status, resp)
	}

	// Sync lock now blocked: 409 hasExclusiveLock. Exclusive by another
	// client too.
	status, resp = acquire(1, 1, "desktop-1")
	if status != 409 || resp["code"] != "hasExclusiveLock" {
		t.Fatalf("sync vs exclusive must be 409/hasExclusiveLock, got %d %v", status, resp)
	}
	status, resp = acquire(2, 2, "mobile-1")
	if status != 409 || resp["code"] != "hasExclusiveLock" {
		t.Fatalf("exclusive vs exclusive must be 409/hasExclusiveLock, got %d %v", status, resp)
	}

	// Own exclusive refresh keeps the same lock id.
	_, first := acquire(2, 1, "desktop-2")
	_, second := acquire(2, 1, "desktop-2")
	if first["id"] != second["id"] {
		t.Fatalf("refresh must keep lock id: %v vs %v", first, second)
	}

	// Invalid lock params: 422.
	if status, _ := acquire(9, 1, "x"); status != 422 {
		t.Fatalf("invalid type must 422, got %d", status)
	}

	// Release the exclusive lock so the remaining cases start clean.
	if status := e.requestJSON(t, "DELETE", "/api/locks/2_1_desktop-2", nil, nil); status != 200 {
		t.Fatalf("exclusive release: %d", status)
	}

	// Client ids containing underscores round-trip through release.
	if status, _ := acquire(1, 2, "id_with_underscores"); status != 200 {
		t.Fatal("underscore client id acquire failed")
	}
	if status := e.requestJSON(t, "DELETE", "/api/locks/1_2_id_with_underscores", nil, nil); status != 200 {
		t.Fatal("underscore client id release failed")
	}
	var list struct {
		Items []map[string]any `json:"items"`
	}
	e.requestJSON(t, "GET", "/api/locks", nil, &list)
	for _, l := range list.Items {
		if l["clientId"] == "id_with_underscores" {
			t.Fatal("lock not released")
		}
	}
}

func TestBatchItems(t *testing.T) {
	e := newTestEnv(t)
	idA := strings.Repeat("aa", 16)
	idB := strings.Repeat("bb", 16)

	var resp struct {
		Items map[string]struct {
			Item  *itemJSON `json:"item"`
			Error *struct {
				Message  string `json:"message"`
				HTTPCode int    `json:"httpCode"`
			} `json:"error"`
		} `json:"items"`
		HasMore bool `json:"has_more"`
	}
	status := e.requestJSON(t, "PUT", "/api/batch_items", map[string]any{
		"items": []map[string]string{
			{"name": idA + ".md", "body": string(serializedNote(idA, "", "A", "a", time.Now()))},
			{"name": idB + ".md", "body": "malformed"},
		},
	}, &resp)
	if status != 200 {
		t.Fatalf("batch put status %d", status)
	}
	if resp.Items[idA+".md"].Item == nil {
		t.Fatalf("valid batch entry must succeed: %+v", resp.Items)
	}
	entryB := resp.Items[idB+".md"]
	if entryB.Error == nil || entryB.Error.HTTPCode != 422 {
		t.Fatalf("malformed batch entry must carry error.httpCode=422: %+v", entryB)
	}

	// Oversized batch: 413 outright.
	big := strings.Repeat("x", batchPutMaxBytes+1)
	status = e.requestJSON(t, "PUT", "/api/batch_items", map[string]any{
		"items": []map[string]string{{"name": "big.bin", "body": big}},
	}, nil)
	if status != 413 {
		t.Fatalf("oversized batch must 413, got %d", status)
	}

	// Batch delete: existing deleted, missing reported as per-name 404.
	status = e.requestJSON(t, "DELETE", "/api/batch_items", map[string]any{
		"items": []string{idA + ".md", "missing.md"},
	}, &resp)
	if status != 200 {
		t.Fatalf("batch delete status %d", status)
	}
	if resp.Items["missing.md"].Error == nil || resp.Items["missing.md"].Error.HTTPCode != 404 {
		t.Fatalf("missing name must report per-name 404: %+v", resp.Items)
	}
	if resp.Items[idA+".md"].Error != nil {
		t.Fatalf("existing name must delete cleanly: %+v", resp.Items)
	}
	if status, _, _ := e.request(t, "GET", "/api/items/"+idA+".md", "", nil, nil); status != 404 {
		t.Fatal("batch-deleted item still present")
	}

	fmt.Println() // keep fmt import for potential debug use
}

func TestChildrenListing(t *testing.T) {
	e := newTestEnv(t)
	for i := 0; i < 3; i++ {
		id := strings.Repeat(fmt.Sprintf("%02d", i+10), 16)
		e.request(t, "PUT", "/api/items/root:/"+id+".md:/content",
			"application/octet-stream", serializedNote(id, "", "t", "b", time.Now()), nil)
	}
	var page struct {
		Items   []itemJSON `json:"items"`
		HasMore bool       `json:"has_more"`
	}
	status := e.requestJSON(t, "GET", "/api/items/root/children", nil, &page)
	if status != 200 || len(page.Items) != 3 {
		t.Fatalf("children: status %d items %d", status, len(page.Items))
	}
}

func TestEventsAndDebug(t *testing.T) {
	e := newTestEnv(t)
	if status := e.requestJSON(t, "POST", "/api/events", map[string]string{"name": "syncStart"}, nil); status != 200 {
		t.Fatalf("syncStart must be 200")
	}
	if status := e.requestJSON(t, "POST", "/api/events", map[string]string{"name": "bogus"}, nil); status != 404 {
		t.Fatalf("unknown event must 404")
	}
	if status := e.requestJSON(t, "POST", "/api/debug", map[string]string{"action": "clearKeyValues"}, nil); status != 200 {
		t.Fatalf("dev debug clearKeyValues must work")
	}
}
