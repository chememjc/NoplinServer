package web

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// assertAuthHero checks that a rendered auth page carries the hero branding
// block: the wrapper class, the versioned logo URL, and the (admin-
// configurable) app name inside the wordmark div.
func assertAuthHero(t *testing.T, page, body, appName string) {
	t.Helper()
	if !strings.Contains(body, "auth-hero") {
		t.Errorf("%s: missing auth-hero block:\n%s", page, body)
	}
	if !strings.Contains(body, "/branding/logo?v=") {
		t.Errorf("%s: missing versioned branding logo URL:\n%s", page, body)
	}
	wordmark := fmt.Sprintf(`<div class="auth-hero-name">%s</div>`, appName)
	if !strings.Contains(body, wordmark) {
		t.Errorf("%s: missing wordmark %q:\n%s", page, wordmark, body)
	}
}

func TestLoginPageAuthHero(t *testing.T) {
	e := newTestEnv(t)
	resp, body := e.get("/login")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/login status %d", resp.StatusCode)
	}
	assertAuthHero(t, "/login", body, e.handler.appName())
}

func TestLogin2FAPageAuthHero(t *testing.T) {
	e := newTestEnv(t)
	e.enroll2FA(t)

	// Password login yields the pending-2FA cookie (in the jar), not a session;
	// without it /login/2fa redirects back to /login.
	resp := e.postForm("/login", url.Values{"email": {userEmail}, "password": {userPass}})
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/login/2fa" {
		t.Fatalf("2FA login: status %d loc %q", resp.StatusCode, resp.Header.Get("Location"))
	}

	resp, body := e.get("/login/2fa")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/login/2fa status %d", resp.StatusCode)
	}
	assertAuthHero(t, "/login/2fa", body, e.handler.appName())
}
