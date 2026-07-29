package web

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"curtisanalytical.com/noplin/internal/audit"
	"curtisanalytical.com/noplin/internal/config"
	"curtisanalytical.com/noplin/internal/store"
)

// linkSendEnv builds an SMTP-enabled env with a capturing fake mailer, logged
// in as the regular user with a fresh note (not yet published). Returns the
// env, the fake sender, the note's jop id and the session's CSRF token.
func linkSendEnv(t *testing.T) (*testEnv, *fakeSender, string, string) {
	t.Helper()
	e := newTestEnvWith(t, func(c *config.Config) {
		c.SMTP.Enabled = true
		c.SMTP.Host = "smtp.test.local"
		c.SMTP.From = "noplin@test.local"
	})
	fake := &fakeSender{}
	e.handler.mailer = fake
	noteID, token := publishFixture(t, e)
	return e, fake, noteID, token
}

// publishWithPassword publishes noteID with the given password and returns
// the share's public link path.
func publishWithPassword(t *testing.T, e *testEnv, noteID, token, password string) string {
	t.Helper()
	resp := e.postForm("/notes/"+noteID+"/publish", url.Values{
		"csrf": {token}, "password": {password}, "expiry": {"never"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("publish = %d", resp.StatusCode)
	}
	s, err := e.st.Read().ShareByNote(context.Background(), e.userID, noteID)
	if err != nil || s == nil {
		t.Fatalf("share lookup: %v %v", s, err)
	}
	return "/shares/" + s.ID
}

// TestSendLinkHappyPathWithPassword: two recipients with include_password get
// one email each, with the fixed subject, the public link and the password in
// the body, and the send is audited.
func TestSendLinkHappyPathWithPassword(t *testing.T) {
	e, fake, noteID, token := linkSendEnv(t)
	link := publishWithPassword(t, e, noteID, token, "pub-pass-9")

	// The published panel offers the send form.
	_, body := e.get("/notes/" + noteID + "?sharing=1")
	if !strings.Contains(body, "/notes/"+noteID+"/send_link") {
		t.Fatalf("published panel should offer the send form:\n%s", body)
	}

	resp := e.postForm("/notes/"+noteID+"/send_link", url.Values{
		"csrf": {token}, "emails": {"a@x.test, b@x.test"}, "include_password": {"1"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("send_link = %d", resp.StatusCode)
	}
	e.handler.waitBackground()

	sends := fake.getSends()
	if len(sends) != 2 {
		t.Fatalf("captured %d sends, want 2", len(sends))
	}
	for _, s := range sends {
		if s.subject != "Noplin: a note has been shared with you" {
			t.Fatalf("subject = %q, want the fixed subject", s.subject)
		}
		if !strings.Contains(s.body, link) {
			t.Fatalf("body missing the public link %q:\n%s", link, s.body)
		}
		if !strings.Contains(s.body, "pub-pass-9") {
			t.Fatalf("body missing the password:\n%s", s.body)
		}
		if !strings.Contains(s.body, userEmail) {
			t.Fatalf("body missing the sender email:\n%s", s.body)
		}
		if !strings.Contains(s.body, "Secret note") {
			t.Fatalf("body missing the note title:\n%s", s.body)
		}
	}
	if sends[0].to != "a@x.test" || sends[1].to != "b@x.test" {
		t.Fatalf("recipients = %q, %q", sends[0].to, sends[1].to)
	}

	rows, err := e.st.Read().AuditPage(context.Background(),
		store.AuditFilter{Action: audit.PublishLinkSent, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("audit rows = %d, want 1", len(rows))
	}
	if rows[0].Target != noteID {
		t.Fatalf("audit target = %q, want %q", rows[0].Target, noteID)
	}
	if !strings.Contains(rows[0].Detail, "count=2") ||
		!strings.Contains(rows[0].Detail, "a@x.test") ||
		!strings.Contains(rows[0].Detail, "b@x.test") {
		t.Fatalf("audit detail = %q", rows[0].Detail)
	}

	_, body = e.get("/notes/" + noteID)
	if !strings.Contains(body, "Link emailed to 2 address(es).") {
		t.Fatal("success flash missing")
	}
}

// TestSendLinkWithoutIncludePassword: no include_password checkbox means the
// body carries the link but never the password.
func TestSendLinkWithoutIncludePassword(t *testing.T) {
	e, fake, noteID, token := linkSendEnv(t)
	link := publishWithPassword(t, e, noteID, token, "pub-pass-9")

	resp := e.postForm("/notes/"+noteID+"/send_link", url.Values{
		"csrf": {token}, "emails": {"a@x.test"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("send_link = %d", resp.StatusCode)
	}
	e.handler.waitBackground()

	sends := fake.getSends()
	if len(sends) != 1 {
		t.Fatalf("captured %d sends, want 1", len(sends))
	}
	if !strings.Contains(sends[0].body, link) {
		t.Fatalf("body missing the public link:\n%s", sends[0].body)
	}
	if strings.Contains(sends[0].body, "pub-pass-9") {
		t.Fatalf("body leaks the password without opt-in:\n%s", sends[0].body)
	}
}

// TestSendLinkLegacyHashOnlyNeverIncludesPassword: a share protected before
// recoverable storage existed (hash set, plain empty) sends fine but can never
// include a password, whatever the checkbox says.
func TestSendLinkLegacyHashOnlyNeverIncludesPassword(t *testing.T) {
	e, fake, noteID, token := linkSendEnv(t)
	publishWithPassword(t, e, noteID, token, "legacy-pass-1")

	// Simulate the pre-feature row: wipe password_plain, keep the hash.
	if err := e.st.WriteTx(context.Background(), func(q store.Q) error {
		s, err := q.ShareByNote(context.Background(), e.userID, noteID)
		if err != nil || s == nil {
			t.Fatalf("share lookup: %v %v", s, err)
		}
		s.PasswordPlain = ""
		return q.UpdateShare(context.Background(), s)
	}); err != nil {
		t.Fatal(err)
	}

	resp := e.postForm("/notes/"+noteID+"/send_link", url.Values{
		"csrf": {token}, "emails": {"a@x.test"}, "include_password": {"1"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("send_link = %d", resp.StatusCode)
	}
	e.handler.waitBackground()

	sends := fake.getSends()
	if len(sends) != 1 {
		t.Fatalf("captured %d sends, want 1", len(sends))
	}
	if strings.Contains(sends[0].body, "legacy-pass-1") ||
		strings.Contains(sends[0].body, "Password to open the note") {
		t.Fatalf("legacy share leaked a password line:\n%s", sends[0].body)
	}
}

// TestSendLinkTooManyAddresses: more than 10 addresses rejects the whole
// batch with a flash and sends nothing.
func TestSendLinkTooManyAddresses(t *testing.T) {
	e, fake, noteID, token := linkSendEnv(t)
	publishWithPassword(t, e, noteID, token, "")

	var addrs []string
	for i := 0; i < 11; i++ {
		addrs = append(addrs, fmt.Sprintf("r%d@x.test", i))
	}
	resp := e.postForm("/notes/"+noteID+"/send_link", url.Values{
		"csrf": {token}, "emails": {strings.Join(addrs, ", ")}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("send_link = %d", resp.StatusCode)
	}
	e.handler.waitBackground()
	if n := len(fake.getSends()); n != 0 {
		t.Fatalf("oversized batch sent %d emails, want 0", n)
	}
	_, body := e.get("/notes/" + noteID)
	if !strings.Contains(body, "At most 10 addresses per send.") {
		t.Fatal("expected the cap flash")
	}
}

// TestSendLinkInvalidAddressRejectsBatch: any invalid entry — including a
// CR/LF header-injection attempt — rejects the whole batch, names the entry
// in the flash, and nothing is sent (not even to the valid entries).
func TestSendLinkInvalidAddressRejectsBatch(t *testing.T) {
	e, fake, noteID, token := linkSendEnv(t)
	publishWithPassword(t, e, noteID, token, "")

	cases := []struct {
		emails, wantNamed string
	}{
		{"ok@x.test, not-an-email", "not-an-email"},
		{"a@b.c\r\nBcc: x@y.z", "Bcc"},
	}
	for _, tc := range cases {
		resp := e.postForm("/notes/"+noteID+"/send_link", url.Values{
			"csrf": {token}, "emails": {tc.emails}})
		if resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("emails=%q: status %d", tc.emails, resp.StatusCode)
		}
		_, body := e.get("/notes/" + noteID)
		if !strings.Contains(body, "Invalid email address") || !strings.Contains(body, tc.wantNamed) {
			t.Fatalf("emails=%q: flash should name the bad entry:\n%s", tc.emails, body)
		}
	}
	// Empty list: flash, nothing sent.
	resp := e.postForm("/notes/"+noteID+"/send_link", url.Values{
		"csrf": {token}, "emails": {" , "}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("empty list status %d", resp.StatusCode)
	}
	_, body := e.get("/notes/" + noteID)
	if !strings.Contains(body, "Enter at least one email address.") {
		t.Fatal("expected the empty-list flash")
	}

	e.handler.waitBackground()
	if n := len(fake.getSends()); n != 0 {
		t.Fatalf("invalid submissions sent %d emails, want 0", n)
	}
}

// TestSendLinkOwnerOnly: a non-owner (the admin) posting against someone
// else's published note gets a 404, indistinguishable from an unpublished
// note — which also 404s for its own owner.
func TestSendLinkOwnerOnly(t *testing.T) {
	e, fake, noteID, token := linkSendEnv(t)
	publishWithPassword(t, e, noteID, token, "")

	// Non-owner: the admin's session posts against the user's published note.
	e.login(adminEmail, adminPass)
	adminToken := e.csrf()
	resp := e.postForm("/notes/"+noteID+"/send_link", url.Values{
		"csrf": {adminToken}, "emails": {"a@x.test"}})
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("non-owner send_link = %d, want 404", resp.StatusCode)
	}

	// Unpublished note: 404 even for the owner.
	e.login(userEmail, userPass)
	token = e.csrf()
	folderID := e.createFolder("Other", token)
	unpublished := e.createNote(folderID, "Private", "body", token)
	resp = e.postForm("/notes/"+unpublished+"/send_link", url.Values{
		"csrf": {token}, "emails": {"a@x.test"}})
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unpublished send_link = %d, want 404", resp.StatusCode)
	}

	e.handler.waitBackground()
	if n := len(fake.getSends()); n != 0 {
		t.Fatalf("refused submissions sent %d emails, want 0", n)
	}
}

// TestSendLinkRateLimited: each submission draws one token from the per-user
// bucket (default 20 per window), so the 21st post is refused with a flash
// and sends nothing new.
func TestSendLinkRateLimited(t *testing.T) {
	e, fake, noteID, token := linkSendEnv(t)
	publishWithPassword(t, e, noteID, token, "")

	limit := config.Default().Security.LoginMaxAttempts // the shared limiter's budget
	for i := 0; i < limit; i++ {
		resp := e.postForm("/notes/"+noteID+"/send_link", url.Values{
			"csrf": {token}, "emails": {fmt.Sprintf("r%d@x.test", i)}})
		if resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("post %d: status %d", i, resp.StatusCode)
		}
		e.handler.waitBackground()
	}
	if n := len(fake.getSends()); n != limit {
		t.Fatalf("sent %d emails within the budget, want %d", n, limit)
	}

	resp := e.postForm("/notes/"+noteID+"/send_link", url.Values{
		"csrf": {token}, "emails": {"over@x.test"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("over-limit post: status %d", resp.StatusCode)
	}
	e.handler.waitBackground()
	if n := len(fake.getSends()); n != limit {
		t.Fatalf("rate-limited post still sent email: %d -> %d", limit, n)
	}
	_, body := e.get("/notes/" + noteID)
	if !strings.Contains(body, "Too many link emails sent") {
		t.Fatal("expected the rate-limit flash")
	}
}

// TestSendLinkSMTPDisabled: with email off the form is absent from the note
// page and a direct POST is refused with an explanation, sending nothing.
func TestSendLinkSMTPDisabled(t *testing.T) {
	e := newTestEnv(t) // SMTP disabled by default
	fake := &fakeSender{}
	e.handler.mailer = fake
	noteID, token := publishFixture(t, e)
	resp := e.postForm("/notes/"+noteID+"/publish", url.Values{
		"csrf": {token}, "expiry": {"never"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("publish = %d", resp.StatusCode)
	}

	_, body := e.get("/notes/" + noteID + "?sharing=1")
	if strings.Contains(body, "send_link") {
		t.Fatal("send form must not render with SMTP disabled")
	}

	resp = e.postForm("/notes/"+noteID+"/send_link", url.Values{
		"csrf": {token}, "emails": {"a@x.test"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("send_link = %d", resp.StatusCode)
	}
	_, body = e.get("/notes/" + noteID)
	if !strings.Contains(body, "Email is not configured on this server.") {
		t.Fatal("expected the not-configured flash")
	}
	e.handler.waitBackground()
	if n := len(fake.getSends()); n != 0 {
		t.Fatalf("disabled SMTP sent %d emails, want 0", n)
	}
}

// TestSendLinkCSRFRequired: the endpoint refuses a post without a token.
func TestSendLinkCSRFRequired(t *testing.T) {
	e, fake, noteID, token := linkSendEnv(t)
	publishWithPassword(t, e, noteID, token, "")

	resp := e.postForm("/notes/"+noteID+"/send_link", url.Values{
		"emails": {"a@x.test"}}) // no csrf
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("send_link without csrf = %d, want 403", resp.StatusCode)
	}
	e.handler.waitBackground()
	if n := len(fake.getSends()); n != 0 {
		t.Fatalf("csrf-less post sent %d emails, want 0", n)
	}
}
