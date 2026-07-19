package service

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"curtisanalytical.com/noplin/internal/db"
	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/store"
	"curtisanalytical.com/noplin/internal/store/sqldb"
)

func itemsTestStore(t *testing.T) store.Store {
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

func itemsTestUser(t *testing.T, st store.Store, maxItemSize int64) *model.User {
	t.Helper()
	u := &model.User{ID: model.NewID(), Email: model.NewID() + "@t.local", PasswordHash: "x",
		Enabled: true, MaxItemSize: maxItemSize, CreatedTime: 1, UpdatedTime: 1}
	if err := st.WriteTx(context.Background(), func(q store.Q) error {
		return q.CreateUser(context.Background(), u)
	}); err != nil {
		t.Fatal(err)
	}
	return u
}

func TestSaveSizeLimits(t *testing.T) {
	st := itemsTestStore(t)
	ctx := context.Background()
	content := []byte(strings.Repeat("x", 100))

	// Global limit applies when the user has none.
	items := NewItems(st, 50)
	u := itemsTestUser(t, st, 0)
	if _, err := items.Save(ctx, u, "blob.bin", content, ""); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("global limit not enforced: %v", err)
	}

	// A per-user limit overrides the global one (here: more generous).
	u2 := itemsTestUser(t, st, 200)
	if _, err := items.Save(ctx, u2, "blob2.bin", content, ""); err != nil {
		t.Fatalf("per-user limit should override global: %v", err)
	}

	// And a stricter per-user limit wins over a loose global.
	loose := NewItems(st, 0)
	u3 := itemsTestUser(t, st, 10)
	if _, err := loose.Save(ctx, u3, "blob3.bin", content, ""); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("per-user limit not enforced: %v", err)
	}

	// Zero everywhere = unlimited.
	if _, err := loose.Save(ctx, u, "blob4.bin", content, ""); err != nil {
		t.Fatalf("unlimited save failed: %v", err)
	}
}

func TestSaveIfUnchanged(t *testing.T) {
	st := itemsTestStore(t)
	ctx := context.Background()
	items := NewItems(st, 0)
	u := itemsTestUser(t, st, 0)

	it, err := items.Save(ctx, u, "info.json", []byte(`{"v":1}`), "")
	if err != nil {
		t.Fatal(err)
	}

	// Matching expected time: applies.
	it2, err := items.SaveIfUnchanged(ctx, u, "info.json", []byte(`{"v":2}`), "", it.UpdatedTime)
	if err != nil {
		t.Fatalf("clean CAS save failed: %v", err)
	}

	// Stale expected time (the first version's): conflict, content untouched.
	if _, err := items.SaveIfUnchanged(ctx, u, "info.json", []byte(`{"v":3}`), "", it.UpdatedTime); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale CAS save: err = %v, want ErrConflict", err)
	}
	got, err := st.Read().ItemByName(ctx, u.ID, "info.json")
	if err != nil || got == nil {
		t.Fatal(err)
	}
	if string(got.Content) != `{"v":2}` {
		t.Fatalf("conflicted write must not apply, content = %s", got.Content)
	}

	// Missing item counts as a conflict too (concurrent delete).
	if _, err := items.SaveIfUnchanged(ctx, u, "missing.bin", []byte("x"), "", it2.UpdatedTime); !errors.Is(err, ErrConflict) {
		t.Fatalf("missing-item CAS save: err = %v, want ErrConflict", err)
	}
}
