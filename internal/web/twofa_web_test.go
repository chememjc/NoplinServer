package web

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/pquerna/otp/totp"
	"golang.org/x/crypto/bcrypt"

	"curtisanalytical.com/noplin/internal/audit"
	"curtisanalytical.com/noplin/internal/config"
	"curtisanalytical.com/noplin/internal/db"
	"curtisanalytical.com/noplin/internal/email"
	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/service"
	"curtisanalytical.com/noplin/internal/settings"
	"curtisanalytical.com/noplin/internal/store"
	"curtisanalytical.com/noplin/internal/store/sqldb"
)

// enroll2FA sets up and enables TOTP for the env's primary user, returning the
// plaintext base32 secret so the test can compute login codes, plus the
// one-time recovery codes.
func (e *testEnv) enroll2FA(t *testing.T) (secret string, recovery []string) {
	t.Helper()
	ctx := context.Background()
	enr, err := e.handler.twofa.Setup(ctx, e.user)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := e.st.Read().UserByID(ctx, e.userID)
	code, err := totp.GenerateCode(enr.Secret, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	recovery, err = e.handler.twofa.Enable(ctx, u, code)
	if err != nil {
		t.Fatal(err)
	}
	return enr.Secret, recovery
}

func TestLogin2FAChallengeFlow(t *testing.T) {
	e := newTestEnv(t)
	secret, _ := e.enroll2FA(t)

	// Correct password now yields the challenge, NOT a session.
	resp := e.postForm("/login", url.Values{"email": {userEmail}, "password": {userPass}})
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/login/2fa" {
		t.Fatalf("2FA user login: status %d loc %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	for _, c := range resp.Cookies() {
		if c.Name == sessionCookie && c.Value != "" {
			t.Fatal("2FA login must not set a full session cookie before the challenge")
		}
	}

	// The challenge page is reachable (pending cookie in the jar).
	resp, _ = e.get("/login/2fa")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("challenge page status %d", resp.StatusCode)
	}

	// Wrong code: rejected, still no session.
	resp = e.postForm("/login/2fa", url.Values{"code": {"000000"}})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong 2FA code status %d", resp.StatusCode)
	}

	// Correct code: session granted.
	code, _ := totp.GenerateCode(secret, time.Now())
	resp = e.postForm("/login/2fa", url.Values{"code": {code}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("correct 2FA code status %d", resp.StatusCode)
	}
	var gotSession bool
	for _, c := range resp.Cookies() {
		if c.Name == sessionCookie && c.Value != "" {
			gotSession = true
		}
	}
	if !gotSession {
		t.Fatal("correct 2FA code must issue a session cookie")
	}
	// The app is now reachable.
	resp, _ = e.get("/notebooks")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("post-2FA /notebooks status %d", resp.StatusCode)
	}
}

// TestLogin2FAFieldAutofillSignals pins the markup password managers key on
// to offer TOTP autofill on the challenge page. Bitwarden qualifies a field
// via autocomplete="one-time-code" or strong keywords ("totp",
// "verification code") in its id/name/labels — but DISQUALIFIES it when
// "recovery" or "backup" appears in any of those signals, including text to
// the left of / above the field. So: the positive signals must be present,
// the account email must ride along for multi-step association, and the
// recovery-code hint may only appear AFTER the form closes.
func TestLogin2FAFieldAutofillSignals(t *testing.T) {
	e := newTestEnv(t)
	e.enroll2FA(t)

	resp := e.postForm("/login", url.Values{"email": {userEmail}, "password": {userPass}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("login status %d", resp.StatusCode)
	}
	resp, body := e.get("/login/2fa")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("challenge page status %d", resp.StatusCode)
	}
	if cc := resp.Header.Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		t.Fatalf("Cache-Control = %q, want no-store (page embeds the account email)", cc)
	}

	for _, want := range []string{
		`id="totp"`,
		`autocomplete="one-time-code"`,
		`inputmode="numeric"`,
		`Verification code`,
		`autocomplete="username"`,
		`value="` + userEmail + `"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("challenge page missing autofill signal %q", want)
		}
	}

	lower := strings.ToLower(body)
	formEnd := strings.Index(lower, "</form>")
	if formEnd < 0 {
		t.Fatal("no form on the challenge page")
	}
	for _, banned := range []string{"recovery", "backup"} {
		if i := strings.Index(lower, banned); i >= 0 && i < formEnd {
			t.Errorf("%q appears before the form closes (index %d < %d) — poisons password-manager OTP detection", banned, i, formEnd)
		}
	}

	// The failure re-render must stay clean too: its error wording renders
	// above the field, where a "recovery" would disqualify autofill on retry.
	resp = e.postForm("/login/2fa", url.Values{"code": {"000000"}})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong code status %d", resp.StatusCode)
	}
	req, err := http.NewRequest(http.MethodPost, e.srv.URL+"/login/2fa", strings.NewReader(url.Values{"code": {"000000"}}.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rr, err := e.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(rr.Body)
	rr.Body.Close()
	lower = strings.ToLower(string(b))
	if formEnd = strings.Index(lower, "</form>"); formEnd < 0 {
		t.Fatal("no form on the failure re-render")
	}
	for _, banned := range []string{"recovery", "backup"} {
		if i := strings.Index(lower, banned); i >= 0 && i < formEnd {
			t.Errorf("failure re-render: %q before the form closes — poisons autofill on retry", banned)
		}
	}
}

// TestLogin2FAEnforcedWhenFeatureDisabled asserts that turning feature.twofa
// off does NOT downgrade an already-enrolled user to password-only login
// (Fix 2): the second-factor challenge still runs and no full session is issued
// before the code.
func TestLogin2FAEnforcedWhenFeatureDisabled(t *testing.T) {
	e := newTestEnv(t)
	e.enroll2FA(t)

	// Globally disable the 2FA feature flag.
	if err := e.handler.settings.SetBool(context.Background(), settings.FeatureTwoFA, false); err != nil {
		t.Fatal(err)
	}
	if e.handler.featureEnabled("twofa") {
		t.Fatal("precondition: feature.twofa should be disabled")
	}

	// Correct password must STILL yield the challenge, not a session.
	resp := e.postForm("/login", url.Values{"email": {userEmail}, "password": {userPass}})
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/login/2fa" {
		t.Fatalf("enrolled user with feature off: status %d loc %q, want /login/2fa",
			resp.StatusCode, resp.Header.Get("Location"))
	}
	for _, c := range resp.Cookies() {
		if c.Name == sessionCookie && c.Value != "" {
			t.Fatal("feature-disabled 2FA login must not set a full session before the challenge")
		}
	}
}

func TestLogin2FARecoveryCodeSingleUse(t *testing.T) {
	e := newTestEnv(t)
	_, recovery := e.enroll2FA(t)

	// Password → challenge.
	e.postForm("/login", url.Values{"email": {userEmail}, "password": {userPass}})

	// A recovery code completes login.
	resp := e.postForm("/login/2fa", url.Values{"code": {recovery[0]}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("recovery code login status %d", resp.StatusCode)
	}

	// Log out, then the same recovery code must now fail.
	csrf := e.csrf()
	e.postForm("/logout", url.Values{"csrf": {csrf}})
	e.postForm("/login", url.Values{"email": {userEmail}, "password": {userPass}})
	resp = e.postForm("/login/2fa", url.Values{"code": {recovery[0]}})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("reused recovery code should be rejected, got %d", resp.StatusCode)
	}
}

func TestAdminReset2FAClearsIt(t *testing.T) {
	e := newTestEnv(t)
	secret, _ := e.enroll2FA(t)
	_ = secret

	// Admin logs in and resets the user's 2FA.
	e.login(adminEmail, adminPass)
	csrf := e.csrf()
	resp := e.postForm("/admin/users/"+e.userID+"/2fa/reset", url.Values{"csrf": {csrf}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("admin 2FA reset status %d", resp.StatusCode)
	}
	u, _ := e.st.Read().UserByID(context.Background(), e.userID)
	if u.TOTPEnabled || u.TOTPSecret != "" {
		t.Fatalf("admin reset should clear 2FA: %+v", u)
	}

	// With 2FA cleared the user logs in with password alone.
	jar, _ := cookiejar.New(nil)
	e.client.Jar = jar // fresh cookies
	resp = e.postForm("/login", url.Values{"email": {userEmail}, "password": {userPass}})
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/notebooks" {
		t.Fatalf("password-only login after reset: status %d loc %q", resp.StatusCode, resp.Header.Get("Location"))
	}
}

// --- password reset (needs an email sender) --------------------------------

type captureSender struct{ to, subject, body string }

func (c *captureSender) Send(to, subject, body string) error {
	c.to, c.subject, c.body = to, subject, body
	return nil
}

var resetLinkRe = regexp.MustCompile(`/reset/([0-9a-f]+)`)

func TestPasswordResetRoundTrip(t *testing.T) {
	ctx := context.Background()
	d, err := db.OpenSQLite(filepath.Join(t.TempDir(), "test.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	st := sqldb.New(d)
	t.Cleanup(func() { st.Close() })

	hash, _ := bcrypt.GenerateFromPassword([]byte("oldpass12"), bcrypt.MinCost)
	now := time.Now().UnixMilli()
	user := &model.User{ID: model.NewID(), Email: "reset@test.local", PasswordHash: string(hash),
		Enabled: true, CreatedTime: now, UpdatedTime: now}
	if err := st.WriteTx(ctx, func(q store.Q) error { return q.CreateUser(ctx, user) }); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.Env = "dev"
	cfg.SMTP.Enabled = true
	// featureEnabled("smtp") requires a deliverable configuration (host +
	// From), not just the toggle.
	cfg.SMTP.Host = "smtp.test.local"
	cfg.SMTP.From = "noplin@test.local"
	auth := service.NewAuth(st, cfg.SessionTTL())
	items := service.NewItems(st, 0)
	shares := service.NewShares(st)
	shares.SetItems(items) // server-side share stamping, as production wires it
	twoFA := newTestTwoFA(t, st)
	sender := &captureSender{}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	handler := NewHandler(cfg, st, auth, items, shares, twoFA, sender, settings.NewService(st), audit.New(st, log), log, nil)
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}

	// Establish a pre-existing session; it must be revoked by the reset.
	oldSess, err := auth.CreateSession(ctx, user, model.SessionWeb)
	if err != nil {
		t.Fatal(err)
	}

	// Request a reset link.
	if _, err := client.PostForm(srv.URL+"/forgot", url.Values{"email": {user.Email}}); err != nil {
		t.Fatal(err)
	}
	// Token issuance and delivery are detached from the request so that a
	// known address is not distinguishable from an unknown one by latency.
	handler.waitBackground()
	if sender.to != user.Email {
		t.Fatalf("reset email not sent to user, got %q", sender.to)
	}
	m := resetLinkRe.FindStringSubmatch(sender.body)
	if m == nil {
		t.Fatalf("no reset link in email body: %q", sender.body)
	}
	token := m[1]

	// The reset form loads.
	resp, err := client.Get(srv.URL + "/reset/" + token)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("reset form status %d", resp.StatusCode)
	}

	// Submit a new password.
	resp, err = client.PostForm(srv.URL+"/reset/"+token, url.Values{"password": {"brandnew99"}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/login" {
		t.Fatalf("reset submit status %d loc %q", resp.StatusCode, resp.Header.Get("Location"))
	}

	// New password works; old one does not.
	if _, err := auth.VerifyPassword(ctx, user.Email, "brandnew99"); err != nil {
		t.Fatalf("new password should authenticate: %v", err)
	}
	if _, err := auth.VerifyPassword(ctx, user.Email, "oldpass12"); err == nil {
		t.Fatal("old password must no longer authenticate")
	}

	// The pre-existing session was revoked.
	if got, _ := st.Read().SessionByID(ctx, oldSess.ID); got != nil {
		t.Fatal("password reset must revoke existing sessions")
	}

	// The token is single-use: a second submit is rejected.
	resp, err = client.PostForm(srv.URL+"/reset/"+token, url.Values{"password": {"another123"}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusSeeOther {
		t.Fatal("reused reset token must not succeed")
	}
}

func TestForgotUnconfiguredWhenSMTPDisabled(t *testing.T) {
	e := newTestEnv(t) // mailer nil, SMTP disabled
	_, body := e.get("/forgot")
	if !strings.Contains(body, "not configured") {
		t.Fatalf("disabled SMTP /forgot should explain it is unconfigured, got:\n%s", body)
	}
	// email.ErrDisabled exists as the sentinel for the SMTP-off path.
	_ = email.ErrDisabled
}
