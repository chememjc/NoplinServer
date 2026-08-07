package service

import (
	"context"
	"testing"
	"time"

	"curtisanalytical.com/noplin/internal/model"
)

func TestPublicNoteShareHonorsExpiry(t *testing.T) {
	st := itemsTestStore(t)
	ctx := context.Background()
	owner := itemsTestUser(t, st, 0)
	items := NewItems(st, 0)
	// Create two notes the owner can publish.
	notePast := model.NewID()
	noteFuture := model.NewID()
	for _, id := range []string{notePast, noteFuture} {
		body := []byte("Title\n\nid: " + id + "\nparent_id: \ntype_: 1\n")
		if _, err := items.Save(ctx, owner, id+".md", body, ""); err != nil {
			t.Fatal(err)
		}
	}
	shares := NewShares(st)
	shares.SetItems(items)
	past := time.Now().Add(-time.Hour).UnixMilli()
	sh, err := shares.PublishNote(ctx, owner, notePast, "", past, false, false)
	if err != nil {
		t.Fatal(err)
	}
	got, err := shares.PublicNoteShare(ctx, sh.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got != nil {
		t.Fatal("expired share must be treated as not found")
	}
	future := time.Now().Add(time.Hour).UnixMilli()
	sh2, err := shares.PublishNote(ctx, owner, noteFuture, "", future, false, false)
	if err != nil {
		t.Fatal(err)
	}
	got2, err := shares.PublicNoteShare(ctx, sh2.ID)
	if err != nil || got2 == nil {
		t.Fatalf("unexpired share missing: %v %+v", err, got2)
	}
}
