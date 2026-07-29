package web

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/store"
)

// tempPasswordRe matches the credential line in the temp-password invite email.
var tempPasswordRe = regexp.MustCompile(`Temporary password: ([A-Za-z0-9]{16})`)

// flagUser flips password-policy fields on a user directly in the store.
func flagUser(t *testing.T, e *testEnv, userID string, mutate func(*model.User)) {
	t.Helper()
	if err := e.st.WriteTx(context.Background(), func(q store.Q) error {
		u, err := q.UserByID(context.Background(), userID)
		if err != nil || u == nil {
			t.Fatalf("load user: %v %v", u, err)
		}
		mutate(u)
		u.UpdatedTime = time.Now().UnixMilli()
		return q.UpdateUser(context.Background(), u)
	}); err != nil {
		t.Fatal(err)
	}
}

func loadUser(t *testing.T, e *testEnv, email string) *model.User {
	t.Helper()
	u, err := e.st.Read().UserByEmail(context.Background(), email)
	if err != nil || u == nil {
		t.Fatalf("load %s: %v %v", email, u, err)
	}
	return u
}

// TestAdminCreateUserTempPassword: forced-reset mode generates a 16-char
// temporary password, emails it, flags the account, and that password signs
// in on the web (where the gate takes over).
func TestAdminCreateUserTempPassword(t *testing.T) {
	e, fake, token := smtpTestEnv(t)

	resp := e.postForm("/admin/users", url.Values{
		"csrf": {token}, "email": {"newbie@test.local"}, "force_reset": {"1"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("create = %d", resp.StatusCode)
	}
	e.handler.waitBackground()

	u := loadUser(t, e, "newbie@test.local")
	if !u.MustChangePassword {
		t.Fatal("created user should carry must_change_password")
	}
	sends := fake.getSends()
	if len(sends) != 1 || sends[0].to != "newbie@test.local" {
		t.Fatalf("sends = %+v, want one invite", sends)
	}
	if !strings.Contains(sends[0].subject, "invited") {
		t.Fatalf("subject = %q", sends[0].subject)
	}
	m := tempPasswordRe.FindStringSubmatch(sends[0].body)
	if m == nil {
		t.Fatalf("no temporary password in body:\n%s", sends[0].body)
	}
	if !strings.Contains(sends[0].body, "/login") {
		t.Fatal("invite body should carry the login URL")
	}
	// The emailed credential verifies against the stored hash.
	if bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(m[1])) != nil {
		t.Fatal("emailed temporary password does not match the stored hash")
	}
	// The admin flash must NOT leak the temp password when SMTP delivered it.
	_, body := e.get("/admin/users")
	if strings.Contains(body, m[1]) {
		t.Fatal("temporary password leaked into the admin flash despite SMTP")
	}
}

// TestAdminCreateUserTempPasswordNoSMTP: with email off the password is shown
// once in the flash and gone on the next page load.
func TestAdminCreateUserTempPasswordNoSMTP(t *testing.T) {
	e := newTestEnv(t)
	e.login(adminEmail, adminPass)
	token := e.csrf()

	resp := e.postForm("/admin/users", url.Values{
		"csrf": {token}, "email": {"nomail@test.local"}, "force_reset": {"1"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("create = %d", resp.StatusCode)
	}
	_, body := e.get("/admin/users")
	m := tempPasswordRe2.FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("flash should show the temporary password once")
	}
	_, body2 := e.get("/admin/users")
	if strings.Contains(body2, m[1]) {
		t.Fatal("temporary password must not survive a second page load")
	}
}

// tempPasswordRe2 finds a 16-char alphanumeric run in the no-SMTP flash.
var tempPasswordRe2 = regexp.MustCompile(`deliver it securely: ([A-Za-z0-9]{16})`)

// TestAdminCreateUserPermanentNeverEmailed: unchecked box + typed password →
// no flag, and the invite email carries no password.
func TestAdminCreateUserPermanentNeverEmailed(t *testing.T) {
	e, fake, token := smtpTestEnv(t)

	resp := e.postForm("/admin/users", url.Values{
		"csrf": {token}, "email": {"perm@test.local"}, "password": {"long-perm-password"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("create = %d", resp.StatusCode)
	}
	e.handler.waitBackground()

	if u := loadUser(t, e, "perm@test.local"); u.MustChangePassword {
		t.Fatal("permanent-password user must not carry the flag")
	}
	sends := fake.getSends()
	if len(sends) != 1 {
		t.Fatalf("sends = %+v, want one announcement", sends)
	}
	if strings.Contains(sends[0].body, "long-perm-password") {
		t.Fatal("permanent password leaked into email")
	}
	if !strings.Contains(sends[0].body, "administrator provides") {
		t.Fatalf("announcement body should point at the admin, got:\n%s", sends[0].body)
	}
}

// TestAdminCreateForceResetWithPasswordRejected: ticking the box AND typing a
// password is ambiguous and refused.
func TestAdminCreateForceResetWithPasswordRejected(t *testing.T) {
	e := newTestEnv(t)
	e.login(adminEmail, adminPass)
	resp := e.postForm("/admin/users", url.Values{
		"csrf": {e.csrf()}, "email": {"both@test.local"}, "password": {"somepassword"}, "force_reset": {"1"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if u, _ := e.st.Read().UserByEmail(context.Background(), "both@test.local"); u != nil {
		t.Fatal("user must not be created when the form is ambiguous")
	}
}

// TestAdminResetPasswordForceFlag: the per-user reset form can set the flag.
func TestAdminResetPasswordForceFlag(t *testing.T) {
	e := newTestEnv(t)
	e.login(adminEmail, adminPass)
	resp := e.postForm("/admin/users/"+e.userID+"/password", url.Values{
		"csrf": {e.csrf()}, "password": {"brand-new-pass"}, "force_reset": {"1"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("reset = %d", resp.StatusCode)
	}
	if u := loadUser(t, e, userEmail); !u.MustChangePassword {
		t.Fatal("force_reset checkbox on admin reset should set the flag")
	}
}

// TestForcedResetGateConfinesAndReleases is the end-to-end forced flow: a
// flagged user is confined to /account/password, a wrong current password is
// rejected, and a successful change clears the flag, revokes other sessions
// and frees the account.
func TestForcedResetGateConfinesAndReleases(t *testing.T) {
	e := newTestEnv(t)
	flagUser(t, e, e.userID, func(u *model.User) { u.MustChangePassword = true })

	// A second, pre-existing session (another browser) to prove revocation.
	other := e.freshClient()
	e.postFormAs(other, "/login", url.Values{"email": {userEmail}, "password": {userPass}})

	e.login(userEmail, userPass) // temp password still works on the web
	resp, _ := e.get("/notebooks")
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/account/password" {
		t.Fatalf("flagged user on /notebooks = %d -> %q, want confinement", resp.StatusCode, resp.Header.Get("Location"))
	}
	resp, body := e.get("/account/password")
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "must set a new password") {
		t.Fatalf("/account/password = %d, forced notice missing", resp.StatusCode)
	}
	token := csrfRe.FindStringSubmatch(body)
	if token == nil {
		t.Fatal("no csrf on the change form")
	}

	// Wrong current password → bounced back, flag intact.
	resp = e.postForm("/account/password", url.Values{
		"csrf": {token[1]}, "current": {"wrong-wrong"}, "password": {"new-password-1"}, "confirm": {"new-password-1"}})
	if resp.Header.Get("Location") != "/account/password" {
		t.Fatalf("wrong current should redirect back, got %q", resp.Header.Get("Location"))
	}
	if u := loadUser(t, e, userEmail); !u.MustChangePassword {
		t.Fatal("flag must survive a failed attempt")
	}

	// Mismatched confirmation → bounced back.
	resp = e.postForm("/account/password", url.Values{
		"csrf": {token[1]}, "current": {userPass}, "password": {"new-password-1"}, "confirm": {"different"}})
	if resp.Header.Get("Location") != "/account/password" {
		t.Fatalf("mismatch should redirect back, got %q", resp.Header.Get("Location"))
	}

	// Success → flag cleared, redirected to /notebooks, old session revoked.
	resp = e.postForm("/account/password", url.Values{
		"csrf": {token[1]}, "current": {userPass}, "password": {"new-password-1"}, "confirm": {"new-password-1"}})
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/notebooks" {
		t.Fatalf("change = %d -> %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	if u := loadUser(t, e, userEmail); u.MustChangePassword {
		t.Fatal("flag should be cleared after a successful change")
	}
	if resp, _ := e.get("/notebooks"); resp.StatusCode != http.StatusOK {
		t.Fatalf("released user should reach /notebooks, got %d", resp.StatusCode)
	}
	// The other browser's session died with the change.
	req, _ := http.NewRequest(http.MethodGet, e.srv.URL+"/notebooks", nil)
	otherResp, err := other.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	otherResp.Body.Close()
	if otherResp.StatusCode != http.StatusSeeOther || otherResp.Header.Get("Location") != "/login" {
		t.Fatalf("other session should be revoked, got %d -> %q", otherResp.StatusCode, otherResp.Header.Get("Location"))
	}
}

// TestForcedResetBeforeForcedEnrollment: a user under BOTH the must-change and
// require-2FA flags lands on the password page first with no redirect loop,
// and only after changing the password is confined to 2FA enrollment.
func TestForcedResetBeforeForcedEnrollment(t *testing.T) {
	e := newTestEnv(t)
	flagUser(t, e, e.userID, func(u *model.User) {
		u.MustChangePassword = true
		u.TOTPRequired = true
	})
	e.login(userEmail, userPass)

	resp, _ := e.get("/notebooks")
	if resp.Header.Get("Location") != "/account/password" {
		t.Fatalf("both flags: want password gate first, got %q", resp.Header.Get("Location"))
	}
	resp, body := e.get("/account/password")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/account/password under both flags = %d (redirect loop?)", resp.StatusCode)
	}
	token := csrfRe.FindStringSubmatch(body)
	e.postForm("/account/password", url.Values{
		"csrf": {token[1]}, "current": {userPass}, "password": {"new-password-1"}, "confirm": {"new-password-1"}})
	resp, _ = e.get("/notebooks")
	if resp.Header.Get("Location") != "/account" {
		t.Fatalf("after password change the 2FA gate should take over, got %q", resp.Header.Get("Location"))
	}
}

// TestAccountPasswordChangeCSRF: the change form enforces CSRF.
func TestAccountPasswordChangeCSRF(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	resp := e.postForm("/account/password", url.Values{
		"current": {userPass}, "password": {"new-password-1"}, "confirm": {"new-password-1"}})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("no-csrf change = %d, want 403", resp.StatusCode)
	}
}

// TestEmailedResetClearsForcedFlag: completing the emailed token reset counts
// as satisfying the forced change.
func TestEmailedResetClearsForcedFlag(t *testing.T) {
	e := newTestEnv(t)
	flagUser(t, e, e.userID, func(u *model.User) { u.MustChangePassword = true })

	raw := model.NewID()
	now := time.Now().UnixMilli()
	if err := e.st.WriteTx(context.Background(), func(q store.Q) error {
		return q.CreatePasswordResetToken(context.Background(), &model.PasswordResetToken{
			ID: model.NewID(), UserID: e.userID, TokenHash: hashResetToken(raw),
			ExpiresTime: now + 3600_000, CreatedTime: now})
	}); err != nil {
		t.Fatal(err)
	}
	resp := e.postForm("/reset/"+raw, url.Values{"password": {"chosen-by-user-1"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("reset = %d", resp.StatusCode)
	}
	if u := loadUser(t, e, userEmail); u.MustChangePassword {
		t.Fatal("emailed reset should clear the forced flag")
	}
}
