package web

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// virtualHrefs are the sidebar link fragments for the three phantom
// notebooks; their presence/absence is how these tests detect the nodes.
var virtualHrefs = []string{"virtual=shared-with-me", "virtual=shared-by-me", "virtual=published"}

// TestVirtualSidebarHiddenWhenEmpty: a fresh account shows none of the three
// phantom notebooks — zero counts hide the nodes entirely.
func TestVirtualSidebarHiddenWhenEmpty(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	resp, body := e.get("/notebooks")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("notebooks = %d", resp.StatusCode)
	}
	for _, href := range virtualHrefs {
		if strings.Contains(body, href) {
			t.Fatalf("fresh account leaked phantom entry %q:\n%s", href, body)
		}
	}
}

// TestVirtualSharedWithMe: after receiving a note-user share the recipient's
// sidebar grows a "Shared with me" node (count 1) and its page lists the note
// with title, owner email, access label, and a working /notes/ link.
func TestVirtualSharedWithMe(t *testing.T) {
	e := newTestEnv(t)
	noteID, _, _, adminEnv, _ := noteShareFixture(t, e, false)

	_, body := adminEnv.get("/notebooks")
	if !strings.Contains(body, "virtual=shared-with-me") || !strings.Contains(body, "Shared with me") {
		t.Fatalf("recipient sidebar missing Shared with me node:\n%s", body)
	}
	for _, href := range []string{"virtual=shared-by-me", "virtual=published"} {
		if strings.Contains(body, href) {
			t.Fatalf("recipient sidebar leaked %q", href)
		}
	}

	resp, body := adminEnv.get("/notebooks?virtual=shared-with-me")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("shared-with-me page = %d", resp.StatusCode)
	}
	for _, want := range []string{"virtuallist", "Handout", userEmail, "read-only", "/notes/" + noteID} {
		if !strings.Contains(body, want) {
			t.Fatalf("shared-with-me listing missing %q:\n%s", want, body)
		}
	}
}

// TestVirtualOwnerListings: the owner's sidebar shows "Shared with others"
// for their note-user shares and "Published notes" once something is
// published; the listings carry recipient count and public URL. Unsharing and
// unpublishing drop the counts to zero and the nodes disappear.
func TestVirtualOwnerListings(t *testing.T) {
	e := newTestEnv(t)
	noteID, privateID, _, adminEnv, token := noteShareFixture(t, e, false)
	ctx := context.Background()

	_, body := e.get("/notebooks")
	if !strings.Contains(body, "virtual=shared-by-me") || !strings.Contains(body, "Shared with others") {
		t.Fatalf("owner sidebar missing Shared with others node:\n%s", body)
	}
	if strings.Contains(body, "virtual=published") {
		t.Fatal("Published notes node should be hidden before any publish")
	}

	if resp := e.postForm("/notes/"+privateID+"/publish", url.Values{
		"csrf": {token}, "expiry": {"never"}}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("publish = %d", resp.StatusCode)
	}
	_, body = e.get("/notebooks")
	if !strings.Contains(body, "virtual=published") || !strings.Contains(body, "Published notes") {
		t.Fatalf("owner sidebar missing Published notes node after publish:\n%s", body)
	}

	resp, body := e.get("/notebooks?virtual=shared-by-me")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("shared-by-me page = %d", resp.StatusCode)
	}
	for _, want := range []string{"virtuallist", "Handout", "<td>1</td>", "/notes/" + noteID} {
		if !strings.Contains(body, want) {
			t.Fatalf("shared-by-me listing missing %q:\n%s", want, body)
		}
	}

	resp, body = e.get("/notebooks?virtual=published")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("published page = %d", resp.StatusCode)
	}
	share, _ := e.st.Read().ShareByNote(ctx, e.userID, privateID)
	if share == nil {
		t.Fatal("publish share missing from store")
	}
	for _, want := range []string{"virtuallist", "Private", "/shares/" + share.ID, "/notes/" + privateID} {
		if !strings.Contains(body, want) {
			t.Fatalf("published listing missing %q:\n%s", want, body)
		}
	}

	// Unshare and unpublish: every phantom node disappears again.
	_, su, err := e.st.Read().NoteShareForViewer(ctx, adminEnv.userID, noteID)
	if err != nil || su == nil {
		t.Fatalf("note share lookup: su=%v err=%v", su, err)
	}
	if resp := e.postForm("/share_users/"+su.ID+"/remove", url.Values{"csrf": {token}}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("remove recipient = %d", resp.StatusCode)
	}
	if resp := e.postForm("/notes/"+privateID+"/unpublish", url.Values{"csrf": {token}}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("unpublish = %d", resp.StatusCode)
	}
	_, body = e.get("/notebooks")
	for _, href := range virtualHrefs {
		if strings.Contains(body, href) {
			t.Fatalf("phantom entry %q should be gone after unshare/unpublish:\n%s", href, body)
		}
	}
	_, body = adminEnv.get("/notebooks")
	if strings.Contains(body, "virtual=shared-with-me") {
		t.Fatal("recipient's Shared with me node should be gone after unshare")
	}
}

// TestVirtualSlugFuzz: unknown ?virtual= values — a 32-hex jop id, a path
// fragment, an empty value — render the plain notebooks page: HTTP 200,
// normal content, no virtual table, no 500.
func TestVirtualSlugFuzz(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	e.createFolder("Plain", token)

	for _, q := range []string{
		"virtual=" + strings.Repeat("ab", 16), // well-formed jop id
		"virtual=../x",
		"virtual=",
	} {
		resp, body := e.get("/notebooks?" + q)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("?%s = %d, want 200", q, resp.StatusCode)
		}
		if !strings.Contains(body, "Select a notebook to see its notes.") {
			t.Fatalf("?%s should render the plain notebooks page:\n%s", q, body)
		}
		if strings.Contains(body, "virtuallist") {
			t.Fatalf("?%s leaked a virtual listing:\n%s", q, body)
		}
	}
}

// TestVirtualDeletedNoteDisappears: deleting a shared or published note
// removes it from the phantom counts and listings (the store queries join
// items, so dangling shares stop counting).
func TestVirtualDeletedNoteDisappears(t *testing.T) {
	e := newTestEnv(t)
	noteID, privateID, _, adminEnv, token := noteShareFixture(t, e, false)

	if resp := e.postForm("/notes/"+privateID+"/publish", url.Values{
		"csrf": {token}, "expiry": {"never"}}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("publish = %d", resp.StatusCode)
	}
	// Sanity: all three nodes exist across the two accounts.
	_, body := e.get("/notebooks")
	if !strings.Contains(body, "virtual=shared-by-me") || !strings.Contains(body, "virtual=published") {
		t.Fatalf("owner nodes missing before delete:\n%s", body)
	}
	_, body = adminEnv.get("/notebooks")
	if !strings.Contains(body, "virtual=shared-with-me") {
		t.Fatalf("recipient node missing before delete:\n%s", body)
	}

	for _, id := range []string{noteID, privateID} {
		if resp := e.postForm("/notes/"+id+"/delete", url.Values{"csrf": {token}}); resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("delete %s = %d", id, resp.StatusCode)
		}
	}
	_, body = e.get("/notebooks")
	for _, href := range []string{"virtual=shared-by-me", "virtual=published"} {
		if strings.Contains(body, href) {
			t.Fatalf("owner phantom entry %q survived note deletion:\n%s", href, body)
		}
	}
	_, body = adminEnv.get("/notebooks")
	if strings.Contains(body, "virtual=shared-with-me") {
		t.Fatal("recipient phantom entry survived note deletion")
	}
}

// TestVirtualHostileTitleEscaped: a hostile note title renders escaped in the
// phantom listing.
func TestVirtualHostileTitleEscaped(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Mine", token)
	const hostile = "<script>alert(1)</script>"
	noteID := e.createNote(folderID, hostile, "body", token)
	if resp := e.postForm("/notes/"+noteID+"/share_user", url.Values{
		"csrf": {token}, "email": {adminEmail}}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("share_user = %d", resp.StatusCode)
	}

	adminUser, _ := e.st.Read().UserByEmail(context.Background(), adminEmail)
	adminEnv := &testEnv{t: t, srv: e.srv, st: e.st, items: e.items, shares: e.shares,
		client: e.publicClient(), userID: adminUser.ID, user: adminUser, handler: e.handler}
	adminEnv.login(adminEmail, adminPass)

	resp, body := adminEnv.get("/notebooks?virtual=shared-with-me")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("shared-with-me page = %d", resp.StatusCode)
	}
	if strings.Contains(body, hostile) {
		t.Fatalf("hostile title rendered unescaped:\n%s", body)
	}
	if !strings.Contains(body, "&lt;script&gt;alert(1)&lt;/script&gt;") {
		t.Fatalf("escaped hostile title missing from listing:\n%s", body)
	}
}
