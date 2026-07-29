package api

import (
	"context"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/service"
	"curtisanalytical.com/noplin/internal/store"
)

// TestNoteUserSharesInvisibleOnWire pins the web-only property of note-user
// (type 100) shares against every sync-API surface: they must not appear in
// GET /api/shares (either half), GET /api/share_users, or GET /api/shares/{id},
// and PATCHing their membership must fail without granting anything.
func TestNoteUserSharesInvisibleOnWire(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()

	// The env user owns a synced note.
	noteID := strings.Repeat("b3", 16)
	if status, body, _ := e.request(t, "PUT", "/api/items/root:/"+noteID+".md:/content",
		"application/octet-stream", serializedNote(noteID, "", "Wire note", "body", time.Now()), nil); status != 200 {
		t.Fatalf("create note: %d %s", status, body)
	}

	// Second account.
	hash, _ := bcrypt.GenerateFromPassword([]byte(testPassword), bcrypt.MinCost)
	now := time.Now().UnixMilli()
	recipient := &model.User{ID: model.NewID(), Email: "notesharee@test.local",
		PasswordHash: string(hash), Enabled: true, CreatedTime: now, UpdatedTime: now}
	if err := e.st.WriteTx(ctx, func(q store.Q) error {
		return q.CreateUser(ctx, recipient)
	}); err != nil {
		t.Fatal(err)
	}

	// Share the note person-to-person through the service (the web surface).
	owner, _ := e.st.Read().UserByID(ctx, e.userID)
	shares := service.NewShares(e.st)
	su, err := shares.ShareNoteWithUser(ctx, owner, noteID, recipient.Email, true)
	if err != nil {
		t.Fatal(err)
	}
	var noteShareID string
	{
		all, _ := e.st.Read().SharesByOwner(ctx, e.userID)
		for i := range all {
			if all[i].Type == model.ShareNoteUser {
				noteShareID = all[i].ID
			}
		}
	}
	if noteShareID == "" {
		t.Fatal("type-100 share missing")
	}

	// Recipient sync session.
	ownerSession := e.session
	e.session = ""
	var sess struct {
		ID string `json:"id"`
	}
	if status := e.requestJSON(t, "POST", "/api/sessions",
		map[string]string{"email": recipient.Email, "password": testPassword}, &sess); status != 200 {
		t.Fatalf("recipient login: %d", status)
	}
	recipientSession := sess.ID

	assertNoType100 := func(session, path string) {
		t.Helper()
		e.session = session
		var list struct {
			Items []struct {
				ID string `json:"id"`
			} `json:"items"`
		}
		if status := e.requestJSON(t, "GET", path, nil, &list); status != 200 {
			t.Fatalf("GET %s = %d", path, status)
		}
		for _, it := range list.Items {
			if it.ID == noteShareID || it.ID == su.ID {
				t.Fatalf("GET %s leaked note-user share/membership %s", path, it.ID)
			}
		}
	}
	assertNoType100(ownerSession, "/api/shares")
	assertNoType100(recipientSession, "/api/shares")
	assertNoType100(recipientSession, "/api/share_users")

	// The share id itself is unfetchable (public endpoint answers type-1 only).
	e.session = ""
	if status, _, _ := e.request(t, "GET", "/api/shares/"+noteShareID, "", nil, nil); status != 404 {
		t.Fatalf("GET /api/shares/{type100} = %d, want 404", status)
	}

	// PATCHing the membership (the accept flow) must fail and grant nothing.
	e.session = recipientSession
	status, _, _ := e.request(t, "PATCH", "/api/share_users/"+su.ID,
		"application/json", []byte(`{"status":1}`), nil)
	if status < 400 {
		t.Fatalf("PATCH type-100 membership = %d, want an error", status)
	}
	note, _ := e.st.Read().ItemByJopID(ctx, e.userID, noteID)
	if ok, _ := e.st.Read().UserItemExists(ctx, recipient.ID, note.ID); ok {
		t.Fatal("PATCH must not have created user_items rows")
	}
	e.session = ownerSession
}
