package web

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"
)

func TestFormatTimeMS(t *testing.T) {
	cases := []struct {
		ms   int64
		want string
	}{
		{0, ""},
		{-1, ""},
		// 2024-03-05 14:30:00 UTC
		{1709649000000, "2024-03-05 14:30 UTC"},
	}
	for _, tc := range cases {
		if got := formatTimeMS(tc.ms); got != tc.want {
			t.Errorf("formatTimeMS(%d) = %q, want %q", tc.ms, got, tc.want)
		}
	}
}

// TestAdminUsersCreatedColumn pins that the admin user table renders Created
// as a formatted UTC time, not the raw unix-millisecond integer.
func TestAdminUsersCreatedColumn(t *testing.T) {
	e := newTestEnv(t)
	e.login(adminEmail, adminPass)

	resp, body := e.get("/admin/users")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/admin/users status %d", resp.StatusCode)
	}

	if !regexp.MustCompile(`\d{4}-\d{2}-\d{2} \d{2}:\d{2} UTC`).MatchString(body) {
		t.Fatal("no formatted Created timestamp in /admin/users page")
	}

	admin, err := e.st.Read().UserByEmail(context.Background(), adminEmail)
	if err != nil || admin == nil {
		t.Fatalf("admin user missing: %v", err)
	}
	raw := fmt.Sprintf(">%d<", admin.CreatedTime)
	if strings.Contains(body, raw) {
		t.Fatalf("raw epoch %s still rendered in /admin/users page", raw)
	}
}
