package service

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"curtisanalytical.com/noplin/internal/model"
)

func deltaTestNote(id, title, body string) []byte {
	ts := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	return []byte(title + "\n\n" + body + "\n\n" +
		"id: " + id + "\n" +
		"parent_id: \n" +
		"created_time: " + ts + "\n" +
		"updated_time: " + ts + "\n" +
		"type_: 1")
}

func noteID(i byte) string {
	return strings.Repeat(string([]byte{'a' + i%6, '0' + i%10}), 16)
}

// marshalItems returns each delta entry as a raw JSON object so tests can
// assert on jopItem key PRESENCE — the wire switch real clients key off.
func marshalItems(t *testing.T, page *DeltaPage) []map[string]json.RawMessage {
	t.Helper()
	b, err := json.Marshal(page.Items)
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]json.RawMessage
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestDeltaJopItemKeyPresence(t *testing.T) {
	st := itemsTestStore(t)
	ctx := context.Background()
	u := itemsTestUser(t, st, 0)
	items := NewItems(st, 0)

	id := noteID(0)
	if _, err := items.Save(ctx, u, id+".md", deltaTestNote(id, "hello", "world"), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := items.Save(ctx, u, "info.json", []byte(`{"version":3}`), ""); err != nil {
		t.Fatal(err)
	}

	// Feature off (no toggle installed): the jopItem key must be absent from
	// every entry — its presence would flip real clients into with-items mode.
	d := NewDelta(st, 100)
	page, err := d.Changes(ctx, u.ID, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 2 {
		t.Fatalf("want 2 entries, got %d", len(page.Items))
	}
	for _, obj := range marshalItems(t, page) {
		if _, present := obj["jopItem"]; present {
			t.Fatalf("feature off: jopItem key must be absent, got %v", obj)
		}
	}

	// Feature on: EVERY entry carries the key — a parsed object for the note,
	// null for the raw info.json.
	d.SetWithItems(func() bool { return true })
	page, err = d.Changes(ctx, u.ID, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]json.RawMessage{}
	for i, obj := range marshalItems(t, page) {
		raw, present := obj["jopItem"]
		if !present {
			t.Fatalf("feature on: jopItem key missing on entry %d: %v", i, obj)
		}
		byName[page.Items[i].ItemName] = raw
	}
	if string(byName["info.json"]) != "null" {
		t.Fatalf("raw item jopItem must be null, got %s", byName["info.json"])
	}
	var jop map[string]any
	if err := json.Unmarshal(byName[id+".md"], &jop); err != nil {
		t.Fatalf("note jopItem not an object: %v", err)
	}
	if jop["title"] != "hello" || jop["body"] != "world" || jop["type_"] != float64(1) || jop["id"] != id {
		t.Fatalf("note jopItem fields wrong: %v", jop)
	}
	if _, isNum := jop["updated_time"].(float64); !isNum {
		t.Fatalf("updated_time must be a JSON number, got %T", jop["updated_time"])
	}

	// Deletes carry jopItem null.
	if err := items.Delete(ctx, u.ID, id+".md"); err != nil {
		t.Fatal(err)
	}
	page, err = d.Changes(ctx, u.ID, page.Cursor, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 || page.Items[0].Type != model.ChangeDelete {
		t.Fatalf("want one delete entry, got %+v", page.Items)
	}
	if string(marshalItems(t, page)[0]["jopItem"]) != "null" {
		t.Fatal("delete entry jopItem must be null")
	}
}

// TestDeltaByteBudgetTruncation drives the with-items path under a tiny byte
// budget and checks the pages chain losslessly: same entries, same order as an
// unbudgeted run, truncated pages flagged has_more, cursor always resumable.
func TestDeltaByteBudgetTruncation(t *testing.T) {
	st := itemsTestStore(t)
	ctx := context.Background()
	u := itemsTestUser(t, st, 0)
	items := NewItems(st, 0)

	const n = 8
	body := strings.Repeat("x", 2000) // each jopItem ≈ 2KB
	for i := byte(0); i < n; i++ {
		id := noteID(i)
		if _, err := items.Save(ctx, u, id+".md", deltaTestNote(id, "n", body), ""); err != nil {
			t.Fatal(err)
		}
	}

	reference := NewDelta(st, 100)
	reference.SetWithItems(func() bool { return true })
	refPage, err := reference.Changes(ctx, u.ID, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(refPage.Items) != n || refPage.HasMore {
		t.Fatalf("reference run wrong: %d items hasMore=%v", len(refPage.Items), refPage.HasMore)
	}

	budgeted := NewDelta(st, 100)
	budgeted.SetWithItems(func() bool { return true })
	budgeted.SetMaxResponseBytes(5000) // fits ~2 items per page

	var walked []DeltaItem
	cursor := ""
	sawTruncation := false
	for i := 0; i < 50; i++ {
		page, err := budgeted.Changes(ctx, u.ID, cursor, 0)
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Items) == 0 && !page.HasMore {
			break
		}
		if len(page.Items) < n && page.HasMore {
			sawTruncation = true
		}
		if len(page.Items) > 0 {
			for _, obj := range marshalItems(t, page) {
				if _, present := obj["jopItem"]; !present {
					t.Fatal("budgeted page entry missing jopItem key")
				}
			}
		}
		walked = append(walked, page.Items...)
		if page.Cursor == cursor && len(page.Items) == 0 {
			break
		}
		cursor = page.Cursor
	}
	if !sawTruncation {
		t.Fatal("expected at least one budget-truncated page (has_more with a partial window)")
	}
	if len(walked) != len(refPage.Items) {
		t.Fatalf("budgeted walk lost entries: got %d want %d", len(walked), len(refPage.Items))
	}
	for i := range walked {
		if walked[i].ItemName != refPage.Items[i].ItemName || walked[i].Type != refPage.Items[i].Type {
			t.Fatalf("entry %d differs: %+v vs %+v", i, walked[i], refPage.Items[i])
		}
	}
}

// TestDeltaBudgetFloorSingleOversizedItem: one item bigger than the whole
// budget must still ship (prefix floor of 1 raw row), or sync would stall.
func TestDeltaBudgetFloorSingleOversizedItem(t *testing.T) {
	st := itemsTestStore(t)
	ctx := context.Background()
	u := itemsTestUser(t, st, 0)
	items := NewItems(st, 0)

	id := noteID(1)
	huge := strings.Repeat("y", 50_000)
	if _, err := items.Save(ctx, u, id+".md", deltaTestNote(id, "big", huge), ""); err != nil {
		t.Fatal(err)
	}

	d := NewDelta(st, 100)
	d.SetWithItems(func() bool { return true })
	d.SetMaxResponseBytes(1000)

	page, err := d.Changes(ctx, u.ID, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 {
		t.Fatalf("oversized item must still be delivered, got %d entries", len(page.Items))
	}
	var jop map[string]any
	if err := json.Unmarshal(page.Items[0].JopItem, &jop); err != nil || jop["body"] != huge {
		t.Fatalf("oversized item jopItem incomplete: err=%v", err)
	}
	// Nothing was truncated away (the single row was the whole window).
	if page.HasMore {
		next, err := d.Changes(ctx, u.ID, page.Cursor, 0)
		if err != nil || len(next.Items) != 0 {
			t.Fatalf("follow-up page should be empty: %v %+v", err, next)
		}
	}
}

// TestDeltaWithItemsEncryptedItem: E2EE items pass their ciphertext props
// through jopItem typed correctly (encryption_applied as number 1).
func TestDeltaWithItemsEncryptedItem(t *testing.T) {
	st := itemsTestStore(t)
	ctx := context.Background()
	u := itemsTestUser(t, st, 0)
	items := NewItems(st, 0)

	id := noteID(2)
	enc := "id: " + id + "\n" +
		"parent_id: \n" +
		"share_id: \n" +
		"encryption_applied: 1\n" +
		"encryption_cipher_text: JED01000123deadbeef\n" +
		"updated_time: 2026-07-19T00:00:00.000Z\n" +
		"type_: 1"
	if _, err := items.Save(ctx, u, id+".md", []byte(enc), ""); err != nil {
		t.Fatal(err)
	}

	d := NewDelta(st, 100)
	d.SetWithItems(func() bool { return true })
	page, err := d.Changes(ctx, u.ID, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	var jop map[string]any
	if err := json.Unmarshal(page.Items[0].JopItem, &jop); err != nil {
		t.Fatal(err)
	}
	if jop["encryption_applied"] != float64(1) {
		t.Fatalf("encryption_applied must be number 1, got %#v", jop["encryption_applied"])
	}
	if jop["encryption_cipher_text"] != "JED01000123deadbeef" {
		t.Fatalf("cipher text must pass through: %v", jop)
	}
}
