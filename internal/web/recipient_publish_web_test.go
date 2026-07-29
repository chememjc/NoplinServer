package web

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"curtisanalytical.com/noplin/internal/model"
)

// recipientPublishFixture: the primary user shares a notebook (with recipient
// publishing allowed via the create-form checkbox) containing one note with an
// embedded resource; the admin user accepts as a read-only recipient. Returns
// (noteID, resID, folderShareID, adminEnv, ownerCSRF).
func recipientPublishFixture(t *testing.T, e *testEnv) (string, string, string, *testEnv, string) {
	t.Helper()
	ctx := context.Background()
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Team", token)
	resID := model.NewID()
	noteID := e.createNote(folderID, "Shared pic", "Look ![p](:/"+resID+")", token)
	seedResource(t, e, e.user, resID, "p.png", "image/png", []byte("SHARED-BLOB"))

	resp := e.postForm("/notebooks/"+folderID+"/share", url.Values{
		"csrf": {token}, "allow_recipient_publish": {"1"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("share notebook = %d", resp.StatusCode)
	}
	share, err := e.st.Read().ShareByFolder(ctx, e.userID, folderID)
	if err != nil || share == nil {
		t.Fatalf("folder share missing: %v", err)
	}
	if !share.AllowRecipientPublish {
		t.Fatal("create-form checkbox should set allow_recipient_publish")
	}
	if resp := e.postForm("/shares/"+share.ID+"/invite", url.Values{
		"csrf": {token}, "email": {adminEmail}}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("invite = %d", resp.StatusCode)
	}
	adminUser, _ := e.st.Read().UserByEmail(ctx, adminEmail)
	invs, _ := e.shares.IncomingInvitations(ctx, adminUser)
	if len(invs) != 1 {
		t.Fatalf("invitations = %d, want 1", len(invs))
	}
	if err := e.shares.Respond(ctx, adminUser, invs[0].ShareUser.ID, true); err != nil {
		t.Fatal(err)
	}
	adminEnv := &testEnv{t: t, srv: e.srv, st: e.st, items: e.items, shares: e.shares,
		client: e.publicClient(), userID: adminUser.ID, user: adminUser, handler: e.handler}
	adminEnv.login(adminEmail, adminPass)
	return noteID, resID, share.ID, adminEnv, token
}

// TestRecipientPublishEndToEnd: an accepted recipient publishes the owner's
// note from the web UI, the anonymous page (and its embedded resource) works,
// the owner sees the foreign link attributed and can remove it, after which
// the public link is dead.
func TestRecipientPublishEndToEnd(t *testing.T) {
	e := newTestEnv(t)
	noteID, resID, _, adminEnv, _ := recipientPublishFixture(t, e)
	ctx := context.Background()

	// The recipient's note page offers the publish form.
	_, body := adminEnv.get("/notes/" + noteID + "?sharing=1")
	if !strings.Contains(body, "Publish note") {
		t.Fatalf("recipient should see the publish form:\n%s", body)
	}
	aToken := adminEnv.csrf()
	if resp := adminEnv.postForm("/notes/"+noteID+"/publish", url.Values{
		"csrf": {aToken}, "expiry": {"never"}}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("recipient publish = %d", resp.StatusCode)
	}
	share, err := e.st.Read().ShareByNote(ctx, adminEnv.userID, noteID)
	if err != nil || share == nil {
		t.Fatalf("recipient publish share missing: %v", err)
	}

	// Anonymous page renders, and the embedded resource streams through the
	// publisher-access-scoped path (blob owned by the note owner, share owned
	// by the recipient).
	pub := e.publicClient()
	presp, pbody := e.publicGet(pub, "/shares/"+share.ID)
	if presp.StatusCode != http.StatusOK || !strings.Contains(pbody, "Shared pic") {
		t.Fatalf("public page = %d:\n%s", presp.StatusCode, pbody)
	}
	presp, pbody = e.publicGet(pub, "/shares/"+share.ID+"/resource/"+resID)
	if presp.StatusCode != http.StatusOK || pbody != "SHARED-BLOB" {
		t.Fatalf("public resource = %d body %q", presp.StatusCode, pbody)
	}

	// The owner's note page shows the link attributed to the recipient with a
	// removal control; removing it kills the link.
	_, body = e.get("/notes/" + noteID + "?sharing=1")
	if !strings.Contains(body, "Published by <strong>"+adminEmail+"</strong>") {
		t.Fatalf("owner page missing attribution:\n%s", body)
	}
	if resp := e.postForm("/shares/"+share.ID+"/unshare", url.Values{
		"csrf": {e.csrf()}, "back": {"/notes/" + noteID + "?sharing=1"}}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("owner removing recipient link = %d", resp.StatusCode)
	}
	if presp, _ := e.publicGet(pub, "/shares/"+share.ID); presp.StatusCode != http.StatusNotFound {
		t.Fatalf("public page after owner removal = %d, want 404", presp.StatusCode)
	}
}

// TestRecipientPublishBlockedWithoutOptIn: with the share-level flag off the
// recipient gets no publish form and a POST is refused.
func TestRecipientPublishBlockedWithoutOptIn(t *testing.T) {
	e := newTestEnv(t)
	noteID, _, shareID, adminEnv, ownerToken := recipientPublishFixture(t, e)

	// Owner turns the permission off via the panel toggle.
	if resp := e.postForm("/shares/"+shareID+"/recipient_publish", url.Values{
		"csrf": {ownerToken}}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("toggle off = %d", resp.StatusCode)
	}

	_, body := adminEnv.get("/notes/" + noteID + "?sharing=1")
	if strings.Contains(body, "Publish note") {
		t.Fatal("recipient must not see the publish form without the opt-in")
	}
	if !strings.Contains(body, "not enabled for you") {
		t.Fatalf("recipient should see the explanation:\n%s", body)
	}
	aToken := adminEnv.csrf()
	adminEnv.postForm("/notes/"+noteID+"/publish", url.Values{
		"csrf": {aToken}, "expiry": {"never"}})
	if sh, _ := e.st.Read().ShareByNote(context.Background(), adminEnv.userID, noteID); sh != nil {
		t.Fatal("publish must be refused server-side too")
	}

	// The toggle route itself is owner-only.
	if resp := adminEnv.postForm("/shares/"+shareID+"/recipient_publish", url.Values{
		"csrf": {aToken}, "allow": {"1"}}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("recipient toggle = %d", resp.StatusCode)
	}
	share, _ := e.st.Read().ShareByID(context.Background(), shareID)
	if share.AllowRecipientPublish {
		t.Fatal("a recipient must not be able to grant themselves publishing")
	}
}

// TestRecipientPublishRevokedOnRemovalWeb: removing the recipient tears down
// their public link.
func TestRecipientPublishRevokedOnRemovalWeb(t *testing.T) {
	e := newTestEnv(t)
	noteID, _, shareID, adminEnv, ownerToken := recipientPublishFixture(t, e)
	ctx := context.Background()

	aToken := adminEnv.csrf()
	if resp := adminEnv.postForm("/notes/"+noteID+"/publish", url.Values{
		"csrf": {aToken}, "expiry": {"never"}}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("recipient publish = %d", resp.StatusCode)
	}
	pubShare, _ := e.st.Read().ShareByNote(ctx, adminEnv.userID, noteID)
	if pubShare == nil {
		t.Fatal("publish share missing")
	}
	su, _ := e.st.Read().ShareUserByShareAndUser(ctx, shareID, adminEnv.userID)
	if su == nil {
		t.Fatal("membership missing")
	}
	if resp := e.postForm("/share_users/"+su.ID+"/remove", url.Values{
		"csrf": {ownerToken}}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("remove recipient = %d", resp.StatusCode)
	}
	if sh, _ := e.st.Read().ShareByID(ctx, pubShare.ID); sh != nil {
		t.Fatal("recipient's public link must be revoked with their access")
	}
}
