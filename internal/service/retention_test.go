package service

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"curtisanalytical.com/noplin/internal/db"
	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/store"
	"curtisanalytical.com/noplin/internal/store/sqldb"
)

// newTestStore builds a throwaway migrated SQLite store for this package's
// tests. It intentionally duplicates internal/store/sqldb's own unexported
// test helper rather than importing it, since test helpers aren't exported
// across packages.
func newTestStore(t *testing.T) store.Store {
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

func mustWrite(t *testing.T, st store.Store, fn func(store.Q) error) {
	t.Helper()
	if err := st.WriteTx(context.Background(), fn); err != nil {
		t.Fatal(err)
	}
}

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
}

func TestRetentionRunOnce(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	u := &model.User{ID: model.NewID(), Email: "r@example.com", PasswordHash: "x", Enabled: true, CreatedTime: 1, UpdatedTime: 1}
	mustWrite(t, st, func(q store.Q) error { return q.CreateUser(ctx, u) })

	// Item A: create, an old superseded update, and a fresh update.
	// Item B: a lone create (never superseded, must never be pruned).
	changes := []model.Change{
		{ID: model.NewID(), UserID: u.ID, ItemID: "A", ItemName: "a.md", Type: model.ChangeCreate, CreatedTime: 10_000},
		{ID: model.NewID(), UserID: u.ID, ItemID: "A", ItemName: "a.md", Type: model.ChangeUpdate, CreatedTime: 60_000},
		{ID: model.NewID(), UserID: u.ID, ItemID: "A", ItemName: "a.md", Type: model.ChangeUpdate, CreatedTime: 80_000},
		{ID: model.NewID(), UserID: u.ID, ItemID: "B", ItemName: "b.md", Type: model.ChangeCreate, CreatedTime: 90_000},
	}
	for i := range changes {
		c := changes[i]
		mustWrite(t, st, func(q store.Q) error { return q.InsertChange(ctx, &c) })
	}

	oldSession := &model.Session{ID: model.NewID(), UserID: u.ID, Kind: model.SessionAPI, CreatedTime: 10_000, UpdatedTime: 10_000}
	newSession := &model.Session{ID: model.NewID(), UserID: u.ID, Kind: model.SessionAPI, CreatedTime: 90_000, UpdatedTime: 90_000}
	mustWrite(t, st, func(q store.Q) error { return q.CreateSession(ctx, oldSession) })
	mustWrite(t, st, func(q store.Q) error { return q.CreateSession(ctx, newSession) })

	// now=100000, changeTTL=30000ms -> changeCutoff=70000, sessionTTL=50000ms -> sessionCutoff=50000.
	r := NewRetention(st, 30_000*time.Millisecond, 50_000*time.Millisecond, testLogger())
	r.now = func() int64 { return 100_000 }

	if err := r.RunOnce(ctx); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}

	// The superseded update at 60000 (< cutoff 70000, superseded by the one
	// at 80000) must be pruned; everything else must survive.
	for _, c := range changes {
		got, err := st.Read().ChangeByID(ctx, c.ID)
		if err != nil {
			t.Fatal(err)
		}
		wantGone := c.ItemID == "A" && c.Type == model.ChangeUpdate && c.CreatedTime == 60_000
		if wantGone && got != nil {
			t.Fatalf("superseded old update (created_time=60000) should have been pruned")
		}
		if !wantGone && got == nil {
			t.Fatalf("change created_time=%d type=%v should have survived retention", c.CreatedTime, c.Type)
		}
	}

	if got, _ := st.Read().SessionByID(ctx, oldSession.ID); got != nil {
		t.Fatal("old session should have been pruned")
	}
	if got, _ := st.Read().SessionByID(ctx, newSession.ID); got == nil {
		t.Fatal("recent session should have survived retention")
	}
}

func TestRetentionScheduleStopsOnCancel(t *testing.T) {
	st := newTestStore(t)
	r := NewRetention(st, time.Hour, time.Hour, testLogger())

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		r.Schedule(ctx, time.Millisecond)
		close(done)
	}()

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Schedule did not return after context cancellation")
	}
}
