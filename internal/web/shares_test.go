package web

import (
	"context"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"curtisanalytical.com/noplin/internal/audit"
	"curtisanalytical.com/noplin/internal/config"
	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/store"
)

// createNote posts a new note into folderID and returns its jop id.
func (e *testEnv) createNote(folderID, title, body, csrf string) string {
	e.t.Helper()
	resp := e.postForm("/notes", url.Values{
		"folder": {folderID}, "title": {title}, "body": {body}, "csrf": {csrf},
	})
	if resp.StatusCode != http.StatusSeeOther {
		e.t.Fatalf("create note: status %d", resp.StatusCode)
	}
	return strings.TrimPrefix(resp.Header.Get("Location"), "/notes/")
}

// publicClient returns a fresh cookie-jarred client with no session, for
// hitting the unauthenticated public publish endpoints.
func (e *testEnv) publicClient() *http.Client {
	jar, _ := cookiejar.New(nil)
	return &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
}

func (e *testEnv) publicGet(client *http.Client, path string) (*http.Response, string) {
	e.t.Helper()
	resp, err := client.Get(e.srv.URL + path)
	if err != nil {
		e.t.Fatal(err)
	}
	b, _ := readAll(resp)
	return resp, b
}

func readAll(resp *http.Response) (string, error) {
	defer resp.Body.Close()
	var sb strings.Builder
	buf := make([]byte, 4096)
	for {
		n, err := resp.Body.Read(buf)
		sb.Write(buf[:n])
		if err != nil {
			return sb.String(), nil
		}
	}
}

// TestMarkdownSanitizerM9 asserts dangerous link/image URLs are neutralized.
func TestMarkdownSanitizerM9(t *testing.T) {
	e := newTestEnv(t)
	body := "[x](javascript:alert(1)) and ![y](data:text/html,<script>alert(2)</script>) " +
		"and [ok](https://example.com) and ![img](data:image/png;base64,AAAA)"
	out := string(e.handler.renderMarkdown(body))

	if strings.Contains(out, "javascript:") {
		t.Errorf("javascript: URL survived sanitization:\n%s", out)
	}
	if strings.Contains(out, "data:text/html") {
		t.Errorf("data:text/html URL survived sanitization:\n%s", out)
	}
	// The visible link text stays; only the destination is neutralized.
	if !strings.Contains(out, ">x<") {
		t.Errorf("link text lost:\n%s", out)
	}
	// Safe URLs pass through untouched.
	if !strings.Contains(out, "https://example.com") {
		t.Errorf("safe https URL was stripped:\n%s", out)
	}
	if !strings.Contains(out, "data:image/png;base64,AAAA") {
		t.Errorf("data:image URL should be allowed:\n%s", out)
	}
}

// TestMarkdownDataURLScope asserts the tightened data: rules (Fix 4): data:image
// is allowed only for <img>, never as a link href, and SVG (script-capable) is
// rejected even as an image.
func TestMarkdownDataURLScope(t *testing.T) {
	e := newTestEnv(t)

	// A data:image/png used as a LINK destination must be neutralized.
	linkOut := string(e.handler.renderMarkdown("[x](data:image/png;base64,AAAA)"))
	if strings.Contains(linkOut, "data:image/png") {
		t.Errorf("data:image link href should be neutralized:\n%s", linkOut)
	}
	if !strings.Contains(linkOut, `href="#"`) {
		t.Errorf("neutralized link should point at #:\n%s", linkOut)
	}

	// A data:image/png used as an IMAGE is allowed.
	imgOut := string(e.handler.renderMarkdown("![x](data:image/png;base64,AAAA)"))
	if !strings.Contains(imgOut, "data:image/png;base64,AAAA") {
		t.Errorf("data:image/png image should be allowed:\n%s", imgOut)
	}

	// A data:image/svg+xml image is script-capable and must be neutralized.
	svgOut := string(e.handler.renderMarkdown("![x](data:image/svg+xml;base64,PHN2Zz48L3N2Zz4=)"))
	if strings.Contains(svgOut, "data:image/svg") {
		t.Errorf("data:image/svg image should be neutralized:\n%s", svgOut)
	}
	if !strings.Contains(svgOut, `src="#"`) {
		t.Errorf("neutralized image should point at #:\n%s", svgOut)
	}
}

// TestPublicResourceReferencedOnly asserts the public resource sub-route only
// streams resources actually referenced by the published note (Fix 3): a
// referenced resource streams; an unreferenced resource owned by the same user
// is 404 even though its blob exists.
func TestPublicResourceReferencedOnly(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Work", token)

	resID := model.NewID()
	otherID := model.NewID()
	noteID := e.createNote(folderID, "With image", "See ![pic](:/"+resID+") here", token)

	// Two full resources (meta + blob) owned by the same user: one referenced
	// by the note's body, one not. The public route resolves the meta item
	// publisher-access-scoped, so both halves must exist like real sync data.
	ctx := context.Background()
	seedResource(t, e, e.user, resID, "ref.png", "image/png", []byte("REFERENCED-BLOB"))
	seedResource(t, e, e.user, otherID, "other.png", "image/png", []byte("SECRET-BLOB"))

	resp := e.postForm("/notes/"+noteID+"/publish", url.Values{"csrf": {token}, "expiry": {"never"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("publish status %d", resp.StatusCode)
	}
	share, err := e.st.Read().ShareByNote(ctx, e.userID, noteID)
	if err != nil || share == nil {
		t.Fatalf("share not created: %v", err)
	}

	pub := e.publicClient()
	// The referenced resource streams.
	presp, pbody := e.publicGet(pub, "/shares/"+share.ID+"/resource/"+resID)
	if presp.StatusCode != http.StatusOK || pbody != "REFERENCED-BLOB" {
		t.Fatalf("referenced resource: status %d body %q", presp.StatusCode, pbody)
	}
	// The unreferenced resource (same owner) is 404.
	presp, _ = e.publicGet(pub, "/shares/"+share.ID+"/resource/"+otherID)
	if presp.StatusCode != http.StatusNotFound {
		t.Fatalf("unreferenced resource: status %d, want 404", presp.StatusCode)
	}
}

// TestPublishAndUnpublish covers the happy path: publish -> public 200 with
// the rendered body -> unpublish -> public 404.
func TestPublishAndUnpublish(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Work", token)
	noteID := e.createNote(folderID, "Public Note", "Hello **world** body", token)

	// Publish (no password, never expires).
	resp := e.postForm("/notes/"+noteID+"/publish", url.Values{"csrf": {token}, "expiry": {"never"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("publish status %d", resp.StatusCode)
	}
	share, err := e.st.Read().ShareByNote(context.Background(), e.userID, noteID)
	if err != nil || share == nil {
		t.Fatalf("share not created: %v", err)
	}

	// Public page (no session) renders the body.
	pub := e.publicClient()
	presp, pbody := e.publicGet(pub, "/shares/"+share.ID)
	if presp.StatusCode != http.StatusOK {
		t.Fatalf("public share status %d", presp.StatusCode)
	}
	if !strings.Contains(pbody, "<strong>world</strong>") {
		t.Fatalf("public page missing rendered body:\n%s", pbody)
	}
	// The public page must be standalone (no authenticated nav/session leak).
	if strings.Contains(pbody, "Log out") || strings.Contains(pbody, userEmail) {
		t.Fatalf("public page leaked authenticated chrome:\n%s", pbody)
	}
	// The branding header renders the logo as a link back to the login page.
	if !strings.Contains(pbody, `src="/branding/logo?v=`) || !strings.Contains(pbody, `href="/login"`) {
		t.Fatalf("public page missing logo/login header:\n%s", pbody)
	}
	if got := presp.Header.Get("Content-Security-Policy"); got != publicCSP {
		t.Fatalf("public CSP = %q, want %q", got, publicCSP)
	}

	// Unpublish -> public 404.
	resp = e.postForm("/notes/"+noteID+"/unpublish", url.Values{"csrf": {token}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("unpublish status %d", resp.StatusCode)
	}
	presp, _ = e.publicGet(pub, "/shares/"+share.ID)
	if presp.StatusCode != http.StatusNotFound {
		t.Fatalf("after unpublish public status = %d, want 404", presp.StatusCode)
	}
}

func TestPublishPasswordProtected(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Work", token)
	noteID := e.createNote(folderID, "Secret", "top secret body text", token)

	resp := e.postForm("/notes/"+noteID+"/publish", url.Values{
		"csrf": {token}, "password": {"letmein"}, "expiry": {"never"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("publish status %d", resp.StatusCode)
	}
	share, _ := e.st.Read().ShareByNote(context.Background(), e.userID, noteID)

	pub := e.publicClient()
	// Locked: shows prompt, not the body.
	presp, pbody := e.publicGet(pub, "/shares/"+share.ID)
	if presp.StatusCode != http.StatusOK {
		t.Fatalf("locked page status %d", presp.StatusCode)
	}
	if !strings.Contains(pbody, "Password required") || strings.Contains(pbody, "top secret body") {
		t.Fatalf("locked page should hide body:\n%s", pbody)
	}
	// The branding header renders on the locked state too.
	if !strings.Contains(pbody, `src="/branding/logo?v=`) || !strings.Contains(pbody, `href="/login"`) {
		t.Fatalf("locked page missing logo/login header:\n%s", pbody)
	}

	// Wrong password: stays locked.
	presp, pbody = e.publicPost(pub, "/shares/"+share.ID+"/unlock", url.Values{"password": {"wrong"}})
	if presp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong password status %d", presp.StatusCode)
	}
	if strings.Contains(pbody, "top secret body") {
		t.Fatalf("wrong password leaked body:\n%s", pbody)
	}

	// Correct password: sets unlock cookie, redirect, then body renders.
	presp, _ = e.publicPost(pub, "/shares/"+share.ID+"/unlock", url.Values{"password": {"letmein"}})
	if presp.StatusCode != http.StatusSeeOther {
		t.Fatalf("correct password status %d", presp.StatusCode)
	}
	presp, pbody = e.publicGet(pub, "/shares/"+share.ID)
	if presp.StatusCode != http.StatusOK || !strings.Contains(pbody, "top secret body") {
		t.Fatalf("unlocked page should render body, got %d:\n%s", presp.StatusCode, pbody)
	}
}

// publicPost posts a form on the public client (no CSRF token; the public
// unlock route is same-origin-checked, not session-CSRF-checked).
func (e *testEnv) publicPost(client *http.Client, path string, form url.Values) (*http.Response, string) {
	e.t.Helper()
	// No Origin/Referer header: the same-origin check passes for header-less
	// clients (the test server's port differs from the configured BaseURL).
	req, _ := http.NewRequest(http.MethodPost, e.srv.URL+path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := client.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	b, _ := readAll(resp)
	return resp, b
}

func TestPublishExpired(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Work", token)
	noteID := e.createNote(folderID, "Old", "this body has expired away", token)

	// Publish directly through the service with a past expiry.
	past := time.Now().Add(-time.Hour).UnixMilli()
	share, err := e.shares.PublishNote(context.Background(), e.user, noteID, "", past, false, true)
	if err != nil {
		t.Fatal(err)
	}

	pub := e.publicClient()
	presp, pbody := e.publicGet(pub, "/shares/"+share.ID)
	if presp.StatusCode != http.StatusOK {
		t.Fatalf("expired page status %d", presp.StatusCode)
	}
	if !strings.Contains(pbody, "This link has expired.") {
		t.Fatalf("expired page missing message:\n%s", pbody)
	}
	if strings.Contains(pbody, "expired away") {
		t.Fatalf("expired page leaked body:\n%s", pbody)
	}
}

func TestEncryptedPublishGraceful(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()

	noteID := model.NewID()
	content := []byte("id: " + noteID + "\nparent_id: \nencryption_applied: 1\ntype_: 1")
	if _, err := e.items.Save(context.Background(), e.user, noteID+".md", content, ""); err != nil {
		t.Fatal(err)
	}
	// Publishing an encrypted note is allowed server-side.
	resp := e.postForm("/notes/"+noteID+"/publish", url.Values{"csrf": {token}, "expiry": {"never"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("publish status %d", resp.StatusCode)
	}
	share, _ := e.st.Read().ShareByNote(context.Background(), e.userID, noteID)

	pub := e.publicClient()
	presp, pbody := e.publicGet(pub, "/shares/"+share.ID)
	if presp.StatusCode != http.StatusOK {
		t.Fatalf("encrypted public status %d", presp.StatusCode)
	}
	if !strings.Contains(pbody, "end-to-end encrypted and cannot be displayed") {
		t.Fatalf("encrypted page missing graceful message:\n%s", pbody)
	}
}

func TestPublishBadgeOnNoteRow(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Work", token)
	noteID := e.createNote(folderID, "Rowtest", "body", token)

	// Before publishing: no badge on the row.
	_, body := e.get("/notebooks?folder=" + folderID)
	if strings.Contains(body, "🌐 Published") {
		t.Fatalf("badge present before publish:\n%s", body)
	}
	// Publish, then the row shows the published badge.
	e.postForm("/notes/"+noteID+"/publish", url.Values{"csrf": {token}, "expiry": {"never"}})
	_, body = e.get("/notebooks?folder=" + folderID)
	if !strings.Contains(body, "🌐 Published") {
		t.Fatalf("published badge missing on note row:\n%s", body)
	}
}

func TestFolderShareInviteAndAccept(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Team", token)

	// Share the notebook.
	resp := e.postForm("/notebooks/"+folderID+"/share", url.Values{"csrf": {token}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("share notebook status %d", resp.StatusCode)
	}
	share, err := e.st.Read().ShareByFolder(context.Background(), e.userID, folderID)
	if err != nil || share == nil {
		t.Fatalf("folder share not created: %v", err)
	}

	// Invite the admin user (read-only).
	resp = e.postForm("/shares/"+share.ID+"/invite", url.Values{
		"csrf": {token}, "email": {adminEmail},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("invite status %d", resp.StatusCode)
	}

	// The notebooks page (owner) lists the recipient with pending/read-only.
	_, body := e.get("/notebooks")
	if !strings.Contains(body, adminEmail) {
		t.Fatalf("recipient not listed on notebooks page:\n%s", body)
	}
	if !strings.Contains(body, "pending") || !strings.Contains(body, "read-only") {
		t.Fatalf("recipient status/access missing:\n%s", body)
	}
	if !strings.Contains(body, "Stop sharing this notebook") {
		t.Fatalf("unshare button label missing on owner page:\n%s", body)
	}

	// The invitee accepts via the handler.
	adminUser, _ := e.st.Read().UserByEmail(context.Background(), adminEmail)
	invs, _ := e.shares.IncomingInvitations(context.Background(), adminUser)
	if len(invs) != 1 {
		t.Fatalf("expected 1 incoming invitation, got %d", len(invs))
	}
	suID := invs[0].ShareUser.ID

	e2 := &testEnv{t: t, srv: e.srv, st: e.st, items: e.items, shares: e.shares,
		client: e.publicClient(), userID: adminUser.ID, user: adminUser, handler: e.handler}
	e2.login(adminEmail, adminPass)
	atoken := e2.csrf()
	resp = e2.postForm("/share_users/"+suID+"/accept", url.Values{"csrf": {atoken}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("accept status %d", resp.StatusCode)
	}
	su, _ := e.st.Read().ShareUserByID(context.Background(), suID)
	if su == nil || su.Status != model.ShareAccepted {
		t.Fatalf("invitation not accepted: %+v", su)
	}
}

// shareFolderWithAccepted shares folderID, invites email (read-only unless
// canWrite), has the recipient accept, and returns a logged-in env for the
// recipient's browser.
func (e *testEnv) shareFolderWithAccepted(folderID, email, pass, ownerCSRF string, canWrite bool) *testEnv {
	e.t.Helper()
	resp := e.postForm("/notebooks/"+folderID+"/share", url.Values{"csrf": {ownerCSRF}})
	if resp.StatusCode != http.StatusSeeOther {
		e.t.Fatalf("share notebook status %d", resp.StatusCode)
	}
	share, err := e.st.Read().ShareByFolder(context.Background(), e.userID, folderID)
	if err != nil || share == nil {
		e.t.Fatalf("folder share not created: %v", err)
	}

	// No client-side stamping simulation here: the server itself stamps
	// share_id onto the folder subtree when the share is created (see
	// internal/service/sharestamp.go), so accepting the invitation grants the
	// recipient access with no desktop client in the loop.

	form := url.Values{"csrf": {ownerCSRF}, "email": {email}}
	if canWrite {
		form.Set("can_write", "1")
	}
	resp = e.postForm("/shares/"+share.ID+"/invite", form)
	if resp.StatusCode != http.StatusSeeOther {
		e.t.Fatalf("invite status %d", resp.StatusCode)
	}

	recip, err := e.st.Read().UserByEmail(context.Background(), email)
	if err != nil || recip == nil {
		e.t.Fatalf("recipient %s not found: %v", email, err)
	}
	invs, err := e.shares.IncomingInvitations(context.Background(), recip)
	if err != nil || len(invs) != 1 {
		e.t.Fatalf("expected 1 incoming invitation, got %d (%v)", len(invs), err)
	}
	e2 := &testEnv{t: e.t, srv: e.srv, st: e.st, items: e.items, shares: e.shares,
		client: e.freshClient(), userID: recip.ID, user: recip, handler: e.handler}
	e2.login(email, pass)
	resp = e2.postForm("/share_users/"+invs[0].ShareUser.ID+"/accept", url.Values{"csrf": {e2.csrf()}})
	if resp.StatusCode != http.StatusSeeOther {
		e.t.Fatalf("accept status %d", resp.StatusCode)
	}
	return e2
}

// TestSidebarReadOnlyShareBadge: a folder shared to B without write access
// shows up in B's sidebar with the foreign (shared-in) styling and the (RO)
// badge; the owner's own sidebar shows neither marker.
func TestSidebarReadOnlyShareBadge(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("TeamRO", token)
	e2 := e.shareFolderWithAccepted(folderID, adminEmail, adminPass, token, false)

	_, body := e2.get("/notebooks")
	if !strings.Contains(body, `<span class="treelink foreign">TeamRO</span>`) {
		t.Fatalf("recipient sidebar missing foreign shared-folder styling:\n%s", body)
	}
	if !strings.Contains(body, `<span class="ro-badge" title="Read-only share">(RO)</span>`) {
		t.Fatalf("recipient sidebar missing (RO) badge:\n%s", body)
	}

	_, body = e.get("/notebooks")
	if strings.Contains(body, "treelink foreign") {
		t.Fatalf("owner sidebar must not mark own folder foreign:\n%s", body)
	}
	if strings.Contains(body, "ro-badge") {
		t.Fatalf("owner sidebar must not show the (RO) badge:\n%s", body)
	}
}

// TestSidebarReadWriteShareNoROBadge: a read/write share is still foreign in
// the recipient's sidebar but carries no (RO) badge.
func TestSidebarReadWriteShareNoROBadge(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("TeamRW", token)
	e2 := e.shareFolderWithAccepted(folderID, adminEmail, adminPass, token, true)

	_, body := e2.get("/notebooks")
	if !strings.Contains(body, `<span class="treelink foreign">TeamRW</span>`) {
		t.Fatalf("recipient sidebar missing foreign shared-folder styling:\n%s", body)
	}
	if strings.Contains(body, "ro-badge") {
		t.Fatalf("read/write share must not show the (RO) badge:\n%s", body)
	}
}

func TestSharingPostsRequireCSRF(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Work", token)
	noteID := e.createNote(folderID, "N", "b", token)

	// Every new authenticated POST route must reject a missing CSRF token.
	for _, path := range []string{
		"/notes/" + noteID + "/publish",
		"/notes/" + noteID + "/unpublish",
		"/notebooks/" + folderID + "/share",
		"/shares/anyid/invite",
		"/shares/anyid/unshare",
		"/share_users/anyid/accept",
		"/share_users/anyid/reject",
		"/share_users/anyid/leave",
		"/share_users/anyid/remove",
		"/share_users/anyid/access",
		"/shares/anyid/recipient_publish",
		"/notes/" + noteID + "/restore_backup",
		"/notes/" + noteID + "/send_link",
		"/notes/" + noteID + "/share_user",
		"/account/password",
		"/account/note_width",
	} {
		resp := e.postForm(path, url.Values{}) // no csrf
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("POST %s without csrf = %d, want 403", path, resp.StatusCode)
		}
	}
}

// fakeSender records email sends for testing.
type fakeSender struct {
	mu    sync.Mutex
	sends []fakeEmail
	err   error // if set, Send returns this error
}

type fakeEmail struct {
	to      string
	subject string
	body    string
}

func (f *fakeSender) Send(to, subject, body string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	f.sends = append(f.sends, fakeEmail{to: to, subject: subject, body: body})
	return nil
}

func (f *fakeSender) getSends() []fakeEmail {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeEmail(nil), f.sends...)
}

// TestShareInviteNoEmailWhenDisabled verifies that no panic occurs and
// the recipient row is created when mailer is nil.
func TestShareInviteNoEmailWhenDisabled(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Team", token)

	// Share the notebook.
	resp := e.postForm("/notebooks/"+folderID+"/share", url.Values{"csrf": {token}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("share notebook status %d", resp.StatusCode)
	}
	share, err := e.st.Read().ShareByFolder(context.Background(), e.userID, folderID)
	if err != nil || share == nil {
		t.Fatalf("folder share not created: %v", err)
	}

	// Invite a recipient. With mailer=nil, it should still succeed and create the row.
	resp = e.postForm("/shares/"+share.ID+"/invite", url.Values{
		"csrf": {token}, "email": {adminEmail},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("invite status %d", resp.StatusCode)
	}

	// Verify the recipient was created.
	adminUser, _ := e.st.Read().UserByEmail(context.Background(), adminEmail)
	su, _ := e.st.Read().ShareUserByShareAndUser(context.Background(), share.ID, adminUser.ID)
	if su == nil {
		t.Fatalf("expected share user to be created")
	}
}

// TestShareInviteEmailSentWhenSMTPEnabled verifies that an email is sent
// with the folder title and /notebooks URL.
func TestShareInviteEmailSentWhenSMTPEnabled(t *testing.T) {
	e := newTestEnv(t)
	// Enable SMTP by wiring a fake sender and a deliverable config (the
	// feature gate requires a host and From address, not just the toggle).
	fake := &fakeSender{}
	e.handler.mailer = fake
	e.handler.cfg.SMTP.Enabled = true
	e.handler.cfg.SMTP.Host = "smtp.test.local"
	e.handler.cfg.SMTP.From = "noplin@test.local"

	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Marketing", token)

	// Share the notebook.
	resp := e.postForm("/notebooks/"+folderID+"/share", url.Values{"csrf": {token}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("share notebook status %d", resp.StatusCode)
	}
	share, err := e.st.Read().ShareByFolder(context.Background(), e.userID, folderID)
	if err != nil || share == nil {
		t.Fatalf("folder share not created: %v", err)
	}

	// Invite a recipient.
	resp = e.postForm("/shares/"+share.ID+"/invite", url.Values{
		"csrf": {token}, "email": {adminEmail},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("invite status %d", resp.StatusCode)
	}

	// Wait briefly for the async send to complete.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		sends := fake.getSends()
		if len(sends) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	sends := fake.getSends()
	if len(sends) != 1 {
		t.Fatalf("expected 1 email sent, got %d", len(sends))
	}

	email := sends[0]
	if email.to != adminEmail {
		t.Fatalf("email.to = %q, want %q", email.to, adminEmail)
	}
	if !strings.Contains(email.body, "Marketing") {
		t.Fatalf("email body missing folder title 'Marketing':\n%s", email.body)
	}
	if !strings.Contains(email.body, "/notebooks") {
		t.Fatalf("email body missing /notebooks URL:\n%s", email.body)
	}
	if !strings.Contains(email.body, userEmail) {
		t.Fatalf("email body missing inviter email %q:\n%s", userEmail, email.body)
	}
}

// TestShareInviteEmailSendFailureDoesNotFailInvite verifies that
// email send errors do not fail the invitation response.
func TestShareInviteEmailSendFailureDoesNotFailInvite(t *testing.T) {
	e := newTestEnv(t)
	// Enable SMTP with a sender that fails.
	fake := &fakeSender{err: fmt.Errorf("SMTP error")}
	e.handler.mailer = fake
	e.handler.cfg.SMTP.Enabled = true

	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Team", token)

	// Share the notebook.
	resp := e.postForm("/notebooks/"+folderID+"/share", url.Values{"csrf": {token}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("share notebook status %d", resp.StatusCode)
	}
	share, err := e.st.Read().ShareByFolder(context.Background(), e.userID, folderID)
	if err != nil || share == nil {
		t.Fatalf("folder share not created: %v", err)
	}

	// Invite a recipient. Even though the email will fail, the invite should succeed.
	resp = e.postForm("/shares/"+share.ID+"/invite", url.Values{
		"csrf": {token}, "email": {adminEmail},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("invite status %d (should be 303 even if email fails)", resp.StatusCode)
	}

	// Verify the recipient was created despite email failure.
	adminUser, _ := e.st.Read().UserByEmail(context.Background(), adminEmail)
	su, _ := e.st.Read().ShareUserByShareAndUser(context.Background(), share.ID, adminUser.ID)
	if su == nil {
		t.Fatalf("expected share user to be created")
	}
}

func TestPublicUnlockIsRateLimited(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Work", token)
	noteID := e.createNote(folderID, "Secret", "top secret body text", token)

	resp := e.postForm("/notes/"+noteID+"/publish", url.Values{
		"csrf": {token}, "password": {"letmein"}, "expiry": {"never"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("publish status %d", resp.StatusCode)
	}
	share, _ := e.st.Read().ShareByNote(context.Background(), e.userID, noteID)

	// This route is anonymous and each guess costs a bcrypt comparison, so it
	// must not be an unlimited online brute force (or a CPU-exhaustion
	// primitive). The budget is security.login_max_attempts.
	pub := e.publicClient()
	limit := config.Default().Security.LoginMaxAttempts
	throttled := false
	for i := 0; i < limit+2; i++ {
		presp, _ := e.publicPost(pub, "/shares/"+share.ID+"/unlock", url.Values{"password": {"wrong"}})
		if presp.StatusCode == http.StatusTooManyRequests {
			throttled = true
			break
		}
		if presp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("attempt %d: status %d, want 401 or 429", i, presp.StatusCode)
		}
	}
	if !throttled {
		t.Fatalf("unlock accepted more than %d guesses without throttling", limit)
	}

	// Even the correct password is refused while throttled: the limiter runs
	// before any hashing, which is the point.
	presp, body := e.publicPost(pub, "/shares/"+share.ID+"/unlock", url.Values{"password": {"letmein"}})
	if presp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("throttled correct password: status %d, want 429", presp.StatusCode)
	}
	if strings.Contains(body, "top secret body") {
		t.Fatalf("throttled response leaked the note body:\n%s", body)
	}
}

func TestInlineImageMimeAllowlist(t *testing.T) {
	// An uploader controls the resource's declared mime type. Only inert
	// raster types may be echoed back as the Content-Type on an inline
	// response; anything that a browser would treat as an active document
	// must be forced to an octet-stream attachment.
	for _, m := range []string{"image/png", "image/jpeg", "image/gif", "image/webp",
		"IMAGE/PNG", "image/png; charset=utf-8", " image/jpeg "} {
		if !isInlineImageMime(m) {
			t.Errorf("isInlineImageMime(%q) = false, want true", m)
		}
	}
	for _, m := range []string{
		"image/svg+xml",    // scriptable: the whole point of the allowlist
		"image/svg",        //
		"text/html",        //
		"image/png/../bad", //
		"image/",           //
		"",                 //
		"application/pdf",  // renders inline in browsers, but is not an image
		"image/pngx",       // must not match by prefix
	} {
		if isInlineImageMime(m) {
			t.Errorf("isInlineImageMime(%q) = true, want false", m)
		}
	}
}

func TestPublishingKillSwitchDarkensExistingLinks(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Work", token)
	noteID := e.createNote(folderID, "Secret", "top secret body text", token)

	resp := e.postForm("/notes/"+noteID+"/publish", url.Values{
		"csrf": {token}, "expiry": {"never"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("publish status %d", resp.StatusCode)
	}
	share, _ := e.st.Read().ShareByNote(context.Background(), e.userID, noteID)

	pub := e.publicClient()
	presp, body := e.publicGet(pub, "/shares/"+share.ID)
	if presp.StatusCode != http.StatusOK || !strings.Contains(body, "top secret body") {
		t.Fatalf("precondition: published note should render, got %d", presp.StatusCode)
	}

	// An admin turning publishing off mid-incident must stop the exposure,
	// not merely prevent new links.
	if err := e.handler.settings.SetBool(context.Background(), "feature.publishing", false); err != nil {
		t.Fatal(err)
	}
	presp, body = e.publicGet(pub, "/shares/"+share.ID)
	if presp.StatusCode != http.StatusNotFound {
		t.Fatalf("with publishing off, public page status = %d, want 404", presp.StatusCode)
	}
	if strings.Contains(body, "top secret body") {
		t.Fatalf("kill switch did not hide the note body:\n%s", body)
	}

	// And new publishes are refused.
	resp = e.postForm("/notes/"+noteID+"/publish", url.Values{"csrf": {token}, "expiry": {"never"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("publish-while-disabled status %d", resp.StatusCode)
	}
	notes2 := e.createNote(folderID, "Another", "body", token)
	e.postForm("/notes/"+notes2+"/publish", url.Values{"csrf": {token}, "expiry": {"never"}})
	if sh, _ := e.st.Read().ShareByNote(context.Background(), e.userID, notes2); sh != nil {
		t.Fatal("publishing while disabled created a share")
	}
}

// TestSharePanelCollapsedByDefault: the note-view sharing panel is a <details>
// that stays closed until the visitor asks for it (or a share action just
// happened, see TestSharePanelReopensAfterPublish below).
func TestSharePanelCollapsedByDefault(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Work", token)
	noteID := e.createNote(folderID, "Plain note", "body", token)

	_, body := e.get("/notes/" + noteID)
	if !strings.Contains(body, `<details class="sharepanel">`) {
		t.Fatalf("note page missing closed sharepanel <details>:\n%s", body)
	}
	if strings.Contains(body, `<details class="sharepanel" open>`) {
		t.Fatalf("sharepanel should be closed by default:\n%s", body)
	}
}

// TestSharePanelReopensAfterPublish: publishing redirects with ?sharing=1 so
// the panel the user just acted in reopens, instead of swallowing the result
// of their own action behind a closed <details>.
func TestSharePanelReopensAfterPublish(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Work", token)
	noteID := e.createNote(folderID, "Public note", "body", token)

	resp := e.postForm("/notes/"+noteID+"/publish", url.Values{"csrf": {token}, "expiry": {"never"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("publish status %d", resp.StatusCode)
	}
	loc := resp.Header.Get("Location")
	if !strings.Contains(loc, "sharing=1") {
		t.Fatalf("publish redirect Location %q missing sharing=1", loc)
	}
	_, body := e.get(loc)
	if !strings.Contains(body, `<details class="sharepanel" open>`) {
		t.Fatalf("sharepanel should be open right after publishing:\n%s", body)
	}
}

// TestInvitationsPanelOpensForPendingInvite: a pending incoming invitation
// must never hide behind a closed panel, even without ?sharing=1.
func TestInvitationsPanelOpensForPendingInvite(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Team", token)

	resp := e.postForm("/notebooks/"+folderID+"/share", url.Values{"csrf": {token}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("share notebook status %d", resp.StatusCode)
	}
	share, err := e.st.Read().ShareByFolder(context.Background(), e.userID, folderID)
	if err != nil || share == nil {
		t.Fatalf("folder share not created: %v", err)
	}
	resp = e.postForm("/shares/"+share.ID+"/invite", url.Values{
		"csrf": {token}, "email": {adminEmail},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("invite status %d", resp.StatusCode)
	}

	// The invitee (admin) loads /notebooks fresh (no ?sharing=1): the
	// invitations panel must still be open because the invite is pending.
	e2 := &testEnv{t: t, srv: e.srv, st: e.st, items: e.items, shares: e.shares,
		client: e.freshClient(), userID: "", handler: e.handler}
	e2.login(adminEmail, adminPass)
	_, body := e2.get("/notebooks")
	if !strings.Contains(body, `<details class="invitations" open>`) {
		t.Fatalf("invitations panel should be open for a pending invite:\n%s", body)
	}
}

// TestShareUserAccessChange: the owner flips an existing recipient from
// read-only to read/write on the notebooks page; the flip renders, persists
// and is audited.
func TestShareUserAccessChange(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Team", token)
	e.shareFolderWithAccepted(folderID, adminEmail, adminPass, token, false)

	ctx := context.Background()
	share, _ := e.st.Read().ShareByFolder(ctx, e.userID, folderID)
	adminUser, _ := e.st.Read().UserByEmail(ctx, adminEmail)
	su, _ := e.st.Read().ShareUserByShareAndUser(ctx, share.ID, adminUser.ID)

	// Precondition: listed read-only, with the flip-to-writable button.
	_, body := e.get("/notebooks")
	if !strings.Contains(body, "read-only") || !strings.Contains(body, "Allow editing") {
		t.Fatalf("recipient row missing read-only state or toggle:\n%s", body)
	}

	resp := e.postForm("/share_users/"+su.ID+"/access", url.Values{
		"csrf": {token}, "can_write": {"1"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("access change status %d", resp.StatusCode)
	}

	_, body = e.get("/notebooks")
	if !strings.Contains(body, "Recipient access updated.") {
		t.Fatalf("flash missing after access change:\n%s", body)
	}
	if !strings.Contains(body, "read/write") || !strings.Contains(body, "Make read-only") {
		t.Fatalf("recipient row not flipped to read/write:\n%s", body)
	}
	got, _ := e.st.Read().ShareUserByID(ctx, su.ID)
	if got == nil || !got.CanWrite {
		t.Fatalf("can_write not persisted: %+v", got)
	}

	// The change is audited.
	rows, err := e.st.Read().AuditPage(ctx,
		store.AuditFilter{Action: audit.ShareAccessChange, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) == 0 {
		t.Fatal("expected a share.access_change audit row")
	}
	if !strings.Contains(rows[0].Detail, "can_write=true") {
		t.Fatalf("audit detail = %q, want can_write=true", rows[0].Detail)
	}
}

// TestShareUserAccessChangeForbiddenForRecipient: a recipient must not be able
// to grant themselves write access to their own membership.
func TestShareUserAccessChangeForbiddenForRecipient(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Team", token)
	e2 := e.shareFolderWithAccepted(folderID, adminEmail, adminPass, token, false)

	ctx := context.Background()
	share, _ := e.st.Read().ShareByFolder(ctx, e.userID, folderID)
	adminUser, _ := e.st.Read().UserByEmail(ctx, adminEmail)
	su, _ := e.st.Read().ShareUserByShareAndUser(ctx, share.ID, adminUser.ID)

	resp := e2.postForm("/share_users/"+su.ID+"/access", url.Values{
		"csrf": {e2.csrf()}, "can_write": {"1"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("recipient access change status %d", resp.StatusCode)
	}
	_, body := e2.get("/notebooks")
	if !strings.Contains(body, "You are not permitted to do that.") {
		t.Fatalf("forbidden flash missing:\n%s", body)
	}
	got, _ := e.st.Read().ShareUserByID(ctx, su.ID)
	if got == nil || got.CanWrite {
		t.Fatalf("recipient self-upgrade must not persist: %+v", got)
	}
}

// TestShareUserAccessChangeBackValidation: only same-site absolute paths may
// be redirect targets; an absolute URL falls back to the default.
func TestShareUserAccessChangeBackValidation(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Team", token)
	e.shareFolderWithAccepted(folderID, adminEmail, adminPass, token, false)

	ctx := context.Background()
	share, _ := e.st.Read().ShareByFolder(ctx, e.userID, folderID)
	adminUser, _ := e.st.Read().UserByEmail(ctx, adminEmail)
	su, _ := e.st.Read().ShareUserByShareAndUser(ctx, share.ID, adminUser.ID)

	resp := e.postForm("/share_users/"+su.ID+"/access", url.Values{
		"csrf": {token}, "can_write": {"1"}, "back": {"https://evil.example"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("access change status %d", resp.StatusCode)
	}
	if loc := resp.Header.Get("Location"); loc != "/notebooks?sharing=1" {
		t.Fatalf("open redirect: Location = %q, want /notebooks?sharing=1", loc)
	}
}

// TestShareInviteUnknownEmailFlash: inviting an email with no account flashes
// the descriptive message instead of the generic not-found wording.
func TestShareInviteUnknownEmailFlash(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Team", token)

	resp := e.postForm("/notebooks/"+folderID+"/share", url.Values{"csrf": {token}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("share notebook status %d", resp.StatusCode)
	}
	share, err := e.st.Read().ShareByFolder(context.Background(), e.userID, folderID)
	if err != nil || share == nil {
		t.Fatalf("folder share not created: %v", err)
	}

	resp = e.postForm("/shares/"+share.ID+"/invite", url.Values{
		"csrf": {token}, "email": {"ghost@nowhere.example"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("invite status %d", resp.StatusCode)
	}
	_, body := e.get("/notebooks")
	if !strings.Contains(body, "No user with that email exists on this server.") {
		t.Fatalf("unknown-recipient flash missing:\n%s", body)
	}
}
