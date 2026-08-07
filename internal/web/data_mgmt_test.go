package web

import (
	"bytes"
	"context"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/service"
	"curtisanalytical.com/noplin/internal/store"
)

func TestWipeRequiresConfirmEmail(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folder := e.createFolder("Book", token)
	e.createNote(folder, "N", "body", token)

	resp := e.postForm("/import/wipe", url.Values{
		"csrf": {token}, "confirm": {"wrong@example.com"},
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("wrong confirm status = %d, want 400", resp.StatusCode)
	}
	if it, _ := e.st.Read().ItemByJopID(context.Background(), e.userID, folder); it == nil {
		t.Fatal("data wiped without valid confirm")
	}

	resp = e.postForm("/import/wipe", url.Values{
		"csrf": {token}, "confirm": {userEmail},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("wipe status = %d", resp.StatusCode)
	}
	if it, _ := e.st.Read().ItemByJopID(context.Background(), e.userID, folder); it != nil {
		t.Fatal("folder still present after wipe")
	}
}

func TestWipeRejectsCSRF(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folder := e.createFolder("Keep", token)
	resp := e.postForm("/import/wipe", url.Values{
		"csrf": {"not-the-token"}, "confirm": {userEmail},
	})
	if resp.StatusCode == http.StatusOK {
		t.Fatal("wipe succeeded without valid CSRF")
	}
	if it, _ := e.st.Read().ItemByJopID(context.Background(), e.userID, folder); it == nil {
		t.Fatal("folder gone after bad CSRF wipe")
	}
}

func TestNotebookDeleteRequiresTypedConfirm(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folder := e.createFolder("Work", token)
	note := e.createNote(folder, "A", "b", token)

	resp := e.postForm("/notebooks/"+folder+"/delete", url.Values{
		"csrf": {token}, "confirm": {"nope"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if it, _ := e.st.Read().ItemByJopID(context.Background(), e.userID, note); it == nil {
		t.Fatal("note deleted without typed confirm")
	}

	resp = e.postForm("/notebooks/"+folder+"/delete", url.Values{
		"csrf": {token}, "confirm": {"DELETE"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("delete status = %d", resp.StatusCode)
	}
	if it, _ := e.st.Read().ItemByJopID(context.Background(), e.userID, folder); it != nil {
		t.Fatal("folder still present")
	}
	if it, _ := e.st.Read().ItemByJopID(context.Background(), e.userID, note); it != nil {
		t.Fatal("note still present")
	}
}

func TestNoteMove(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	a := e.createFolder("A", token)
	b := e.createFolder("B", token)
	note := e.createNote(a, "Movable", "hi", token)

	resp := e.postForm("/notes/"+note+"/move", url.Values{
		"csrf": {token}, "folder": {b},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("move status = %d", resp.StatusCode)
	}
	it, err := e.st.Read().ItemByJopID(context.Background(), e.userID, note)
	if err != nil || it == nil {
		t.Fatal(err)
	}
	if it.JopParentID != b {
		t.Fatalf("parent = %q, want %q", it.JopParentID, b)
	}
}

func TestNoteMoveForbiddenForFolderShareRecipient(t *testing.T) {
	e := newTestEnv(t)
	// Owner shares a notebook with the primary test user as RW recipient.
	owner := &model.User{ID: model.NewID(), Email: "owner-move@t.local", PasswordHash: "x",
		Enabled: true, CreatedTime: 1, UpdatedTime: 1}
	if err := e.st.WriteTx(context.Background(), func(q store.Q) error {
		return q.CreateUser(context.Background(), owner)
	}); err != nil {
		t.Fatal(err)
	}
	items := service.NewItems(e.st, 0)
	shares := service.NewShares(e.st)
	shares.SetItems(items)
	folderID := model.NewID()
	noteID := model.NewID()
	contentF := "Book\n\n\nid: " + folderID + "\nparent_id: \ncreated_time: 1970-01-01T00:00:01.000Z\nupdated_time: 1970-01-01T00:00:01.000Z\ntype_: 2"
	contentN := "Note\n\nb\n\nid: " + noteID + "\nparent_id: " + folderID + "\ncreated_time: 1970-01-01T00:00:01.000Z\nupdated_time: 1970-01-01T00:00:01.000Z\ntype_: 1"
	if _, err := items.Save(context.Background(), owner, folderID+".md", []byte(contentF), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := items.Save(context.Background(), owner, noteID+".md", []byte(contentN), ""); err != nil {
		t.Fatal(err)
	}
	fs, err := shares.CreateFolderShare(context.Background(), owner, folderID, "")
	if err != nil {
		t.Fatal(err)
	}
	su, err := shares.AddRecipient(context.Background(), owner, fs.ID, userEmail, true, "")
	if err != nil {
		t.Fatal(err)
	}
	// Accept as the logged-in user.
	e.login(userEmail, userPass)
	token := e.csrf()
	if err := shares.Respond(context.Background(), e.user, su.ID, true); err != nil {
		t.Fatal(err)
	}
	// Recipient's own folder as destination.
	mine := e.createFolder("Mine", token)
	resp := e.postForm("/notes/"+noteID+"/move", url.Values{
		"csrf": {token}, "folder": {mine},
	})
	if resp.StatusCode == http.StatusSeeOther {
		// If redirect, ensure parent did not change to recipient folder.
		it, _ := e.st.Read().ItemByJopID(context.Background(), owner.ID, noteID)
		if it != nil && it.JopParentID == mine {
			t.Fatal("folder-share recipient reparented owner note into their notebook")
		}
	}
	it, _ := e.st.Read().ItemByJopID(context.Background(), owner.ID, noteID)
	if it == nil || it.JopParentID != folderID {
		t.Fatalf("owner note parent corrupted: %+v", it)
	}
}

func TestImportOverwriteRequiresConfirm(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folder := e.createFolder("X", token)
	e.createNote(folder, "N", "body", token)

	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	_ = w.WriteField("csrf", token)
	_ = w.WriteField("mode", "overwrite")
	part, _ := w.CreateFormFile("file", "x.jex")
	_, _ = part.Write([]byte{})
	w.Close()

	req, _ := http.NewRequest(http.MethodPost, e.srv.URL+"/import", &body)
	req.Header.Set("Content-Type", w.FormDataContentType())
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 for missing confirm", resp.StatusCode)
	}
	if it, _ := e.st.Read().ItemByJopID(context.Background(), e.userID, folder); it == nil {
		t.Fatal("data wiped without confirm on overwrite")
	}
}

func TestNotebookDeleteIDOR(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	fid := model.NewID()
	owner2 := &model.User{ID: model.NewID(), Email: "owner2@t.local", PasswordHash: "x",
		Enabled: true, CreatedTime: 1, UpdatedTime: 1}
	if err := e.st.WriteTx(context.Background(), func(q store.Q) error {
		return q.CreateUser(context.Background(), owner2)
	}); err != nil {
		t.Fatal(err)
	}
	content := "Book\n\n\nid: " + fid + "\nparent_id: \ncreated_time: 1970-01-01T00:00:01.000Z\nupdated_time: 1970-01-01T00:00:01.000Z\ntype_: 2"
	if _, err := service.NewItems(e.st, 0).Save(context.Background(), owner2, fid+".md", []byte(content), ""); err != nil {
		t.Fatal(err)
	}
	resp := e.postForm("/notebooks/"+fid+"/delete", url.Values{
		"csrf": {token}, "confirm": {"DELETE"},
	})
	if it, _ := e.st.Read().ItemByJopID(context.Background(), owner2.ID, fid); it == nil {
		t.Fatal("IDOR: deleted another user's notebook")
	}
	if resp.StatusCode == http.StatusOK {
		t.Fatal("delete should not succeed for foreign notebook")
	}
}

func TestImportPageRendersModes(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	_, body := e.get("/import")
	for _, want := range []string{"additive", "overwrite", "merge-newest", "backup-wins", "local-wins", "/import/wipe"} {
		if !strings.Contains(body, want) {
			t.Errorf("import page missing %q", want)
		}
	}
}
