package jex

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"curtisanalytical.com/noplin/internal/db"
	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/serial"
	"curtisanalytical.com/noplin/internal/service"
	"curtisanalytical.com/noplin/internal/store"
	"curtisanalytical.com/noplin/internal/store/sqldb"
)

func newTestStore(t *testing.T) *sqldb.Store {
	t.Helper()
	d, err := db.OpenSQLite(filepath.Join(t.TempDir(), "test.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	s := sqldb.New(d)
	t.Cleanup(func() { s.Close() })
	return s
}

func newTestUser(t *testing.T, st store.Store, email string) *model.User {
	t.Helper()
	u := &model.User{
		ID: model.NewID(), Email: email, PasswordHash: "x",
		Enabled: true, CreatedTime: 1, UpdatedTime: 1,
	}
	if err := st.WriteTx(context.Background(), func(q store.Q) error {
		return q.CreateUser(context.Background(), u)
	}); err != nil {
		t.Fatal(err)
	}
	return u
}

// doc builds a serial.Doc from an ordered list of key/value prop pairs; the
// last pair must be "type_"/"<n>". Use hasTitle/title/body for the
// title/body blocks (title-less, body-less types like note_tag pass
// hasTitle=false, body="").
func doc(hasTitle bool, title, body string, kv ...string) *serial.Doc {
	d := &serial.Doc{HasTitle: hasTitle, Title: title, Body: body, Props: &serial.Props{}}
	for i := 0; i+1 < len(kv); i += 2 {
		d.Props.List = append(d.Props.List, serial.Prop{Key: kv[i], Value: kv[i+1]})
	}
	return d
}

func mustSave(t *testing.T, items *service.Items, user *model.User, name string, content []byte) {
	t.Helper()
	if _, err := items.Save(context.Background(), user, name, content, ""); err != nil {
		t.Fatalf("save %s: %v", name, err)
	}
}

// fixture is a fully seeded user's worth of test data: one folder, two
// notes in it (one with a body link to the resource), one resource with a
// blob, one tag, and one note_tag linking the tag to note1.
type fixture struct {
	folderID, note1ID, note2ID, resourceID, tagID, noteTagID string
	blob                                                     []byte
	docs                                                     map[string][]byte // id -> exact saved .md bytes
}

func seedFixture(t *testing.T, items *service.Items, user *model.User) *fixture {
	t.Helper()
	f := &fixture{
		folderID:   model.NewID(),
		note1ID:    model.NewID(),
		note2ID:    model.NewID(),
		resourceID: model.NewID(),
		tagID:      model.NewID(),
		noteTagID:  model.NewID(),
		blob:       []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 1, 2, 3, 4, 5},
		docs:       map[string][]byte{},
	}

	folder := doc(true, "Folder A", "",
		"id", f.folderID, "parent_id", "", "created_time", serial.FormatTime(1000),
		"updated_time", serial.FormatTime(1000), "is_shared", "1", "share_id", "someshare123",
		"type_", "2")
	f.docs[f.folderID] = folder.Bytes()
	mustSave(t, items, user, f.folderID+".md", f.docs[f.folderID])

	note1 := doc(true, "Note One", "Look at ![img](:/"+f.resourceID+") please.",
		"id", f.note1ID, "parent_id", f.folderID, "created_time", serial.FormatTime(2000),
		"updated_time", serial.FormatTime(2000), "is_shared", "0", "share_id", "", "conflict_original_id", "",
		"type_", "1")
	f.docs[f.note1ID] = note1.Bytes()
	mustSave(t, items, user, f.note1ID+".md", f.docs[f.note1ID])

	note2 := doc(true, "Note Two", "Plain body, no links.",
		"id", f.note2ID, "parent_id", f.folderID, "created_time", serial.FormatTime(2100),
		"updated_time", serial.FormatTime(2100), "type_", "1")
	f.docs[f.note2ID] = note2.Bytes()
	mustSave(t, items, user, f.note2ID+".md", f.docs[f.note2ID])

	resource := doc(true, "pic.png", "",
		"id", f.resourceID, "file_extension", "png", "created_time", serial.FormatTime(3000),
		"updated_time", serial.FormatTime(3000), "type_", "4")
	f.docs[f.resourceID] = resource.Bytes()
	mustSave(t, items, user, f.resourceID+".md", f.docs[f.resourceID])
	mustSave(t, items, user, ".resource/"+f.resourceID, f.blob)

	tag := doc(true, "worklist", "",
		"id", f.tagID, "created_time", serial.FormatTime(4000), "updated_time", serial.FormatTime(4000),
		"type_", "5")
	f.docs[f.tagID] = tag.Bytes()
	mustSave(t, items, user, f.tagID+".md", f.docs[f.tagID])

	noteTag := doc(false, "", "",
		"id", f.noteTagID, "note_id", f.note1ID, "tag_id", f.tagID,
		"created_time", serial.FormatTime(5000), "updated_time", serial.FormatTime(5000), "type_", "6")
	f.docs[f.noteTagID] = noteTag.Bytes()
	mustSave(t, items, user, f.noteTagID+".md", f.docs[f.noteTagID])

	return f
}

func readTar(t *testing.T, data []byte) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	tr := tar.NewReader(bytes.NewReader(data))
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("read tar: %v", err)
		}
		content, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("read entry %s: %v", hdr.Name, err)
		}
		out[hdr.Name] = content
	}
	return out
}

func TestExport(t *testing.T) {
	st := newTestStore(t)
	user := newTestUser(t, st, "a@example.com")
	items := service.NewItems(st, 0)
	f := seedFixture(t, items, user)

	var buf bytes.Buffer
	warnings, err := Export(context.Background(), st.Read(), user.ID, &buf)
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}

	entries := readTar(t, buf.Bytes())
	wantNames := []string{
		f.folderID + ".md", f.note1ID + ".md", f.note2ID + ".md",
		f.resourceID + ".md", f.tagID + ".md", f.noteTagID + ".md",
		"resources/" + f.resourceID + ".png",
	}
	if len(entries) != len(wantNames) {
		t.Fatalf("got %d entries, want %d: %v", len(entries), len(wantNames), keys(entries))
	}
	for _, name := range wantNames {
		if _, ok := entries[name]; !ok {
			t.Errorf("missing entry %q", name)
		}
	}
	for id, want := range f.docs {
		got, ok := entries[id+".md"]
		if !ok {
			continue
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s.md content mismatch:\ngot:  %q\nwant: %q", id, got, want)
		}
	}
	if got := entries["resources/"+f.resourceID+".png"]; !bytes.Equal(got, f.blob) {
		t.Errorf("resource blob mismatch: got %v want %v", got, f.blob)
	}
}

func keys(m map[string][]byte) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestImportRemapsAndPreservesStructure(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	user1 := newTestUser(t, st, "a@example.com")
	items1 := service.NewItems(st, 0)
	f := seedFixture(t, items1, user1)

	var buf bytes.Buffer
	if _, err := Export(ctx, st.Read(), user1.ID, &buf); err != nil {
		t.Fatalf("Export: %v", err)
	}
	tarBytes := buf.Bytes()

	user2 := newTestUser(t, st, "b@example.com")
	items2 := service.NewItems(st, 0)
	stats, err := Import(ctx, items2, st, user2, bytes.NewReader(tarBytes))
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	if stats.Folders != 1 || stats.Notes != 2 || stats.Resources != 1 || stats.Tags != 1 ||
		stats.NoteTags != 1 || stats.Blobs != 1 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
	if len(stats.Skipped) != 0 {
		t.Fatalf("unexpected skips: %v", stats.Skipped)
	}

	metas, err := st.Read().ListItemMetas(ctx, user2.ID)
	if err != nil {
		t.Fatal(err)
	}

	originalIDs := map[string]bool{
		f.folderID: true, f.note1ID: true, f.note2ID: true,
		f.resourceID: true, f.tagID: true, f.noteTagID: true,
	}

	var newFolderID, newResourceID, newTagID string
	var note1New, note2New *model.Item
	var noteTagItem *model.Item
	for i := range metas {
		m := &metas[i]
		if m.JopType == 0 {
			continue // the resource blob, name-only
		}
		if originalIDs[m.JopID] {
			t.Errorf("item %s kept an original id %s — no remap happened", m.Name, m.JopID)
		}
		full, err := st.Read().ItemByName(ctx, user2.ID, m.Name)
		if err != nil {
			t.Fatal(err)
		}
		switch m.JopType {
		case model.JopFolder:
			newFolderID = m.JopID
			if full.JopParentID != "" {
				t.Errorf("folder parent_id = %q, want empty (was root)", full.JopParentID)
			}
			gotDoc, err := serial.ParseDoc(full.Content)
			if err != nil {
				t.Fatal(err)
			}
			if v, _ := gotDoc.GetProp("share_id"); v != "" {
				t.Errorf("folder share_id not cleared: %q", v)
			}
			if v, _ := gotDoc.GetProp("is_shared"); v != "0" {
				t.Errorf("folder is_shared not cleared: %q", v)
			}
		case model.JopResource:
			newResourceID = m.JopID
		case model.JopTag:
			newTagID = m.JopID
		case model.JopNote:
			gotDoc, err := serial.ParseDoc(full.Content)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(gotDoc.Body, ":/"+f.resourceID) {
				t.Error("note body still references the old resource id")
			}
			if strings.Contains(gotDoc.Body, "Look at") {
				note1New = full
			} else {
				note2New = full
			}
		case model.JopNoteTag:
			noteTagItem = full
		}
	}

	if newFolderID == "" || newResourceID == "" || newTagID == "" || note1New == nil || note2New == nil || noteTagItem == nil {
		t.Fatalf("did not find all remapped items: folder=%q resource=%q tag=%q note1=%v note2=%v noteTag=%v",
			newFolderID, newResourceID, newTagID, note1New, note2New, noteTagItem)
	}
	if note1New.JopParentID != newFolderID || note2New.JopParentID != newFolderID {
		t.Fatalf("notes did not follow the remapped parent_id: note1=%q note2=%q want=%q",
			note1New.JopParentID, note2New.JopParentID, newFolderID)
	}
	note1Doc, _ := serial.ParseDoc(note1New.Content)
	if !strings.Contains(note1Doc.Body, ":/"+newResourceID) {
		t.Errorf("note1 body does not reference the new resource id %s: %q", newResourceID, note1Doc.Body)
	}

	ntDoc, _ := serial.ParseDoc(noteTagItem.Content)
	gotNoteID, _ := ntDoc.GetProp("note_id")
	gotTagID, _ := ntDoc.GetProp("tag_id")
	if gotNoteID != note1New.JopID {
		t.Errorf("note_tag note_id = %s, want %s", gotNoteID, note1New.JopID)
	}
	if gotTagID != newTagID {
		t.Errorf("note_tag tag_id = %s, want %s", gotTagID, newTagID)
	}

	blob, err := st.Read().ItemByName(ctx, user2.ID, ".resource/"+newResourceID)
	if err != nil {
		t.Fatal(err)
	}
	if blob == nil || !bytes.Equal(blob.Content, f.blob) {
		t.Fatalf("resource blob not saved byte-exact under the new id: %+v", blob)
	}
}

func TestImportDanglingNoteTagSkipped(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	user := newTestUser(t, st, "a@example.com")
	items := service.NewItems(st, 0)

	// A note_tag referencing note_id/tag_id that never appear anywhere
	// else in the archive: nothing to remap them to, so it's dangling.
	noteTag := doc(false, "", "",
		"id", model.NewID(), "note_id", model.NewID(), "tag_id", model.NewID(),
		"created_time", serial.FormatTime(1000), "updated_time", serial.FormatTime(1000), "type_", "6")

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	content := noteTag.Bytes()
	id, _ := noteTag.GetProp("id")
	if err := tw.WriteHeader(&tar.Header{Name: id + ".md", Mode: 0644, Size: int64(len(content))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}

	stats, err := Import(ctx, items, st, user, &buf)
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	if stats.NoteTags != 0 {
		t.Fatalf("dangling note_tag should not be imported, got NoteTags=%d", stats.NoteTags)
	}
	if len(stats.Skipped) != 1 {
		t.Fatalf("expected exactly one skip, got %v", stats.Skipped)
	}
}

func TestImportIsIdempotentAcrossRepeatedRuns(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	user1 := newTestUser(t, st, "a@example.com")
	items1 := service.NewItems(st, 0)
	seedFixture(t, items1, user1)

	var buf bytes.Buffer
	if _, err := Export(ctx, st.Read(), user1.ID, &buf); err != nil {
		t.Fatalf("Export: %v", err)
	}
	tarBytes := buf.Bytes()

	user2 := newTestUser(t, st, "b@example.com")
	items2 := service.NewItems(st, 0)

	stats1, err := Import(ctx, items2, st, user2, bytes.NewReader(tarBytes))
	if err != nil {
		t.Fatalf("first Import: %v", err)
	}
	stats2, err := Import(ctx, items2, st, user2, bytes.NewReader(tarBytes))
	if err != nil {
		t.Fatalf("second Import: %v", err)
	}
	if stats1.Folders != stats2.Folders || stats1.Notes != stats2.Notes {
		t.Fatalf("repeat import produced different counts: %+v vs %+v", stats1, stats2)
	}

	metas, err := st.Read().ListItemMetas(ctx, user2.ID)
	if err != nil {
		t.Fatal(err)
	}
	seenJopIDs := map[string]int{}
	folders, notes := 0, 0
	for _, m := range metas {
		if m.JopType == 0 {
			continue
		}
		seenJopIDs[m.JopID]++
		if m.JopType == model.JopFolder {
			folders++
		}
		if m.JopType == model.JopNote {
			notes++
		}
	}
	if folders != 2 {
		t.Errorf("expected 2 folders after two imports, got %d", folders)
	}
	if notes != 4 {
		t.Errorf("expected 4 notes after two imports, got %d", notes)
	}
	for id, count := range seenJopIDs {
		if count > 1 {
			t.Errorf("jop_id %s reused across imports (count=%d), ids must always be fresh", id, count)
		}
	}
}

func TestImportOverwritePreservesIDs(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	user := newTestUser(t, st, "ow@example.com")
	items := service.NewItems(st, 0)
	f := seedFixture(t, items, user)

	var buf bytes.Buffer
	if _, err := Export(ctx, st.Read(), user.ID, &buf); err != nil {
		t.Fatal(err)
	}

	// Local-only note that overwrite import does not remove (wipe is caller's job).
	extra := model.NewID()
	mustSave(t, items, user, extra+".md", doc(true, "Extra", "x",
		"id", extra, "parent_id", f.folderID, "created_time", serial.FormatTime(1),
		"updated_time", serial.FormatTime(1), "type_", "1").Bytes())

	stats, err := ImportWithMode(ctx, items, st, user, bytes.NewReader(buf.Bytes()), ModeOverwrite)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Updated < 1 {
		t.Fatalf("expected updates, got %+v", stats)
	}
	// Original folder id still present (preserved).
	if it, _ := st.Read().ItemByJopID(ctx, user.ID, f.folderID); it == nil {
		t.Fatal("folder id not preserved")
	}
	if it, _ := st.Read().ItemByJopID(ctx, user.ID, f.note1ID); it == nil {
		t.Fatal("note1 id not preserved")
	}
}

func TestImportMergeNewestAndLocalWins(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	user := newTestUser(t, st, "mg@example.com")
	items := service.NewItems(st, 0)

	noteID := model.NewID()
	folderID := model.NewID()
	// Local note is newer (updated_time 9000).
	mustSave(t, items, user, folderID+".md", doc(true, "F", "",
		"id", folderID, "parent_id", "", "created_time", serial.FormatTime(1000),
		"updated_time", serial.FormatTime(1000), "type_", "2").Bytes())
	mustSave(t, items, user, noteID+".md", doc(true, "LocalNew", "local body",
		"id", noteID, "parent_id", folderID, "created_time", serial.FormatTime(2000),
		"updated_time", serial.FormatTime(9000), "type_", "1").Bytes())

	// Archive has older version of same note id + newer folder title.
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	writeTarMD(t, tw, folderID, doc(true, "F-archive", "",
		"id", folderID, "parent_id", "", "created_time", serial.FormatTime(1000),
		"updated_time", serial.FormatTime(5000), "type_", "2"))
	writeTarMD(t, tw, noteID, doc(true, "ArchiveOld", "archive body",
		"id", noteID, "parent_id", folderID, "created_time", serial.FormatTime(2000),
		"updated_time", serial.FormatTime(3000), "type_", "1"))
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}

	stats, err := ImportWithMode(ctx, items, st, user, bytes.NewReader(buf.Bytes()), ModeMergeNewest)
	if err != nil {
		t.Fatal(err)
	}
	if stats.KeptLocal < 1 {
		t.Fatalf("expected local note kept, stats=%+v", stats)
	}
	it, _ := st.Read().ItemByJopID(ctx, user.ID, noteID)
	d, _ := serial.ParseDoc(it.Content)
	if d.Title != "LocalNew" {
		t.Fatalf("note title = %q, want LocalNew", d.Title)
	}
	// Folder archive is newer → updated.
	ft, _ := st.Read().ItemByJopID(ctx, user.ID, folderID)
	fd, _ := serial.ParseDoc(ft.Content)
	if fd.Title != "F-archive" {
		t.Fatalf("folder title = %q, want F-archive", fd.Title)
	}

	// Local-wins: re-import older archive note, force skip.
	var buf2 bytes.Buffer
	tw2 := tar.NewWriter(&buf2)
	writeTarMD(t, tw2, noteID, doc(true, "ShouldSkip", "x",
		"id", noteID, "parent_id", folderID, "created_time", serial.FormatTime(1),
		"updated_time", serial.FormatTime(99999), "type_", "1"))
	tw2.Close()
	stats2, err := ImportWithMode(ctx, items, st, user, bytes.NewReader(buf2.Bytes()), ModeLocalWins)
	if err != nil {
		t.Fatal(err)
	}
	if stats2.KeptLocal < 1 {
		t.Fatalf("local-wins kept=%d", stats2.KeptLocal)
	}
	it, _ = st.Read().ItemByJopID(ctx, user.ID, noteID)
	d, _ = serial.ParseDoc(it.Content)
	if d.Title != "LocalNew" {
		t.Fatalf("local-wins overwrote title to %q", d.Title)
	}
}

func TestImportBackupWins(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	user := newTestUser(t, st, "bw@example.com")
	items := service.NewItems(st, 0)
	noteID := model.NewID()
	mustSave(t, items, user, noteID+".md", doc(true, "Local", "l",
		"id", noteID, "parent_id", "", "created_time", serial.FormatTime(1),
		"updated_time", serial.FormatTime(99999), "type_", "1").Bytes())

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	writeTarMD(t, tw, noteID, doc(true, "FromBackup", "b",
		"id", noteID, "parent_id", "", "created_time", serial.FormatTime(1),
		"updated_time", serial.FormatTime(1), "type_", "1"))
	tw.Close()

	if _, err := ImportWithMode(ctx, items, st, user, bytes.NewReader(buf.Bytes()), ModeBackupWins); err != nil {
		t.Fatal(err)
	}
	it, _ := st.Read().ItemByJopID(ctx, user.ID, noteID)
	d, _ := serial.ParseDoc(it.Content)
	if d.Title != "FromBackup" {
		t.Fatalf("title = %q, want FromBackup", d.Title)
	}
}

func writeTarMD(t *testing.T, tw *tar.Writer, id string, d *serial.Doc) {
	t.Helper()
	b := d.Bytes()
	hdr := &tar.Header{Name: id + ".md", Mode: 0o644, Size: int64(len(b))}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(b); err != nil {
		t.Fatal(err)
	}
}

// TestImportSkipsForeignOwnedCollision: a preserve-id import must never
// overwrite an item owned by another user, even if it is visible via share.
func TestImportSkipsForeignOwnedCollision(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	owner := newTestUser(t, st, "own@example.com")
	recip := newTestUser(t, st, "rec@example.com")
	items := service.NewItems(st, 0)
	shares := service.NewShares(st)
	shares.SetItems(items)

	folderID := model.NewID()
	noteID := model.NewID()
	mustSave(t, items, owner, folderID+".md", doc(true, "SharedBook", "",
		"id", folderID, "parent_id", "", "created_time", serial.FormatTime(1),
		"updated_time", serial.FormatTime(1), "type_", "2").Bytes())
	mustSave(t, items, owner, noteID+".md", doc(true, "Secret", "owner body",
		"id", noteID, "parent_id", folderID, "created_time", serial.FormatTime(1),
		"updated_time", serial.FormatTime(1), "type_", "1").Bytes())
	fs, err := shares.CreateFolderShare(ctx, owner, folderID, "")
	if err != nil {
		t.Fatal(err)
	}
	su, err := shares.AddRecipient(ctx, owner, fs.ID, recip.Email, true, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := shares.Respond(ctx, recip, su.ID, true); err != nil {
		t.Fatal(err)
	}

	// Recipient imports an archive claiming the same note id.
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	writeTarMD(t, tw, noteID, doc(true, "Pwned", "evil",
		"id", noteID, "parent_id", "", "created_time", serial.FormatTime(1),
		"updated_time", serial.FormatTime(99999), "type_", "1"))
	tw.Close()

	stats, err := ImportWithMode(ctx, items, st, recip, bytes.NewReader(buf.Bytes()), ModeBackupWins)
	if err != nil {
		t.Fatal(err)
	}
	if len(stats.Skipped) < 1 {
		t.Fatalf("expected skip for foreign id, stats=%+v", stats)
	}
	it, _ := st.Read().ItemByJopID(ctx, owner.ID, noteID)
	if it == nil {
		t.Fatal("owner note missing")
	}
	d, _ := serial.ParseDoc(it.Content)
	if d.Title != "Secret" {
		t.Fatalf("owner note overwritten: title=%q", d.Title)
	}
}
