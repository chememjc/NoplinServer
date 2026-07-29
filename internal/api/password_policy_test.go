package api

import (
	"context"
	"strings"
	"testing"

	"curtisanalytical.com/noplin/internal/store"
)

// TestSessionsBlockedWhileMustChangePassword: a valid but admin-flagged
// temporary password must not mint sync sessions — the client gets a 403
// pointing at the web UI, and the account unlocks once the flag clears.
func TestSessionsBlockedWhileMustChangePassword(t *testing.T) {
	e := newTestEnv(t)

	setFlag := func(v bool) {
		if err := e.st.WriteTx(context.Background(), func(q store.Q) error {
			u, err := q.UserByID(context.Background(), e.userID)
			if err != nil || u == nil {
				t.Fatalf("load user: %v %v", u, err)
			}
			u.MustChangePassword = v
			return q.UpdateUser(context.Background(), u)
		}); err != nil {
			t.Fatal(err)
		}
	}

	setFlag(true)
	saved := e.session
	e.session = ""
	var resp struct {
		Error string `json:"error"`
	}
	status := e.requestJSON(t, "POST", "/api/sessions",
		map[string]string{"email": testEmail, "password": testPassword}, &resp)
	e.session = saved
	if status != 403 {
		t.Fatalf("flagged login = %d, want 403", status)
	}
	if !strings.Contains(resp.Error, "web interface") {
		t.Fatalf("error should direct the user to the web UI, got %q", resp.Error)
	}

	// Clearing the flag (the web flow's effect) restores sync logins.
	setFlag(false)
	if id := e.login(t); id == "" {
		t.Fatal("login should succeed after the flag clears")
	}
}
