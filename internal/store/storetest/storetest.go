// Package storetest is a backend-agnostic conformance suite for
// store.Store. Each backend package (e.g. internal/store/sqldb) provides a
// factory that builds a fresh, empty store.Store against its target
// database, and calls storetest.RunConformance to exercise every store.Q
// method the same way regardless of the underlying driver.
package storetest

import (
	"context"
	"errors"
	"testing"

	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/store"
)

// RunConformance exercises every store.Q method against the store.Store
// returned by newStore. newStore is called once per subtest and must return
// a store.Store backed by a fresh (or at least empty-of-conflicting-rows)
// database; it is responsible for registering its own cleanup via
// t.Cleanup, including closing the store.
func RunConformance(t *testing.T, newStore func(t *testing.T) store.Store) {
	t.Run("UserCRUD", func(t *testing.T) { testUserCRUD(t, newStore(t)) })
	t.Run("SessionLifecycle", func(t *testing.T) { testSessionLifecycle(t, newStore(t)) })
	t.Run("ItemCRUDAndMeta", func(t *testing.T) { testItemCRUDAndMeta(t, newStore(t)) })
	t.Run("ChangesOrderingAndPrune", func(t *testing.T) { testChangesOrderingAndPrune(t, newStore(t)) })
	t.Run("LocksUpsertAndExpiry", func(t *testing.T) { testLocksUpsertAndExpiry(t, newStore(t)) })
	t.Run("WriteTxRollback", func(t *testing.T) { testWriteTxRollback(t, newStore(t)) })
}

func mustWrite(t *testing.T, s store.Store, fn func(store.Q) error) {
	t.Helper()
	if err := s.WriteTx(context.Background(), fn); err != nil {
		t.Fatal(err)
	}
}

func testUser(t *testing.T, s store.Store) *model.User {
	t.Helper()
	u := &model.User{
		ID: model.NewID(), Email: "a@example.com", PasswordHash: "x",
		Enabled: true, CreatedTime: 1, UpdatedTime: 1,
	}
	mustWrite(t, s, func(q store.Q) error { return q.CreateUser(context.Background(), u) })
	return u
}

func testUserCRUD(t *testing.T, s store.Store) {
	ctx := context.Background()
	u := testUser(t, s)

	got, err := s.Read().UserByEmail(ctx, "A@EXAMPLE.COM") // case-insensitive lookup
	if err != nil || got == nil || got.ID != u.ID {
		t.Fatalf("UserByEmail case-insensitive lookup failed: %+v err=%v", got, err)
	}

	err = s.WriteTx(ctx, func(q store.Q) error {
		return q.CreateUser(ctx, &model.User{ID: model.NewID(), Email: "a@example.com", PasswordHash: "y", CreatedTime: 1, UpdatedTime: 1})
	})
	if !errors.Is(err, store.ErrDuplicate) {
		t.Fatalf("duplicate email should return ErrDuplicate, got %v", err)
	}

	mustWrite(t, s, func(q store.Q) error {
		u.Enabled = false
		u.UpdatedTime = 2
		return q.UpdateUser(ctx, u)
	})
	got, _ = s.Read().UserByID(ctx, u.ID)
	if got.Enabled {
		t.Fatal("update not persisted")
	}

	if missing, err := s.Read().UserByEmail(ctx, "nobody@example.com"); err != nil || missing != nil {
		t.Fatalf("missing user should be (nil, nil), got %+v, %v", missing, err)
	}

	users, err := s.Read().ListUsers(ctx)
	if err != nil || len(users) != 1 {
		t.Fatalf("ListUsers: %+v err=%v", users, err)
	}
}

func testSessionLifecycle(t *testing.T, s store.Store) {
	ctx := context.Background()
	u := testUser(t, s)

	sess := &model.Session{ID: model.NewID(), UserID: u.ID, Kind: model.SessionAPI, CreatedTime: 100, UpdatedTime: 100}
	mustWrite(t, s, func(q store.Q) error { return q.CreateSession(ctx, sess) })

	got, err := s.Read().SessionByID(ctx, sess.ID)
	if err != nil || got == nil || got.UserID != u.ID {
		t.Fatalf("session lookup: %+v err=%v", got, err)
	}

	var n int64
	mustWrite(t, s, func(q store.Q) error {
		var err error
		n, err = q.DeleteSessionsBefore(ctx, 101)
		return err
	})
	if n != 1 {
		t.Fatalf("expected 1 expired session deleted, got %d", n)
	}
	if got, _ := s.Read().SessionByID(ctx, sess.ID); got != nil {
		t.Fatal("session should be gone")
	}

	sess2 := &model.Session{ID: model.NewID(), UserID: u.ID, Kind: model.SessionWeb, CreatedTime: 200, UpdatedTime: 200}
	mustWrite(t, s, func(q store.Q) error { return q.CreateSession(ctx, sess2) })
	mustWrite(t, s, func(q store.Q) error { return q.DeleteSession(ctx, sess2.ID) })
	if got, _ := s.Read().SessionByID(ctx, sess2.ID); got != nil {
		t.Fatal("explicitly deleted session should be gone")
	}
}

func testItemCRUDAndMeta(t *testing.T, s store.Store) {
	ctx := context.Background()
	u := testUser(t, s)

	it := &model.Item{
		ID: model.NewID(), UserID: u.ID, Name: "abcd1234abcd1234abcd1234abcd1234.md",
		Content: []byte("hello"), ContentSize: 5,
		JopID: "abcd1234abcd1234abcd1234abcd1234", JopType: model.JopNote,
		JopUpdatedTime: 42, CreatedTime: 1, UpdatedTime: 1,
	}
	mustWrite(t, s, func(q store.Q) error { return q.CreateItem(ctx, it) })

	full, err := s.Read().ItemByName(ctx, u.ID, it.Name)
	if err != nil || full == nil || string(full.Content) != "hello" {
		t.Fatalf("full item: %+v err=%v", full, err)
	}
	meta, err := s.Read().ItemMetaByName(ctx, u.ID, it.Name)
	if err != nil || meta == nil || len(meta.Content) != 0 || meta.ContentSize != 5 {
		t.Fatalf("meta item should omit content: %+v err=%v", meta, err)
	}

	err = s.WriteTx(ctx, func(q store.Q) error {
		return q.CreateItem(ctx, &model.Item{ID: model.NewID(), UserID: u.ID, Name: it.Name, Content: []byte{}, CreatedTime: 1, UpdatedTime: 1})
	})
	if !errors.Is(err, store.ErrDuplicate) {
		t.Fatalf("duplicate name should be ErrDuplicate, got %v", err)
	}

	byJop, err := s.Read().ItemByJopID(ctx, u.ID, it.JopID)
	if err != nil || byJop == nil || byJop.ID != it.ID {
		t.Fatalf("ItemByJopID: %+v err=%v", byJop, err)
	}

	byType, err := s.Read().ItemMetasByJopType(ctx, u.ID, model.JopNote)
	if err != nil || len(byType) != 1 || byType[0].ID != it.ID {
		t.Fatalf("ItemMetasByJopType: %+v err=%v", byType, err)
	}

	// Prefix listing must escape LIKE wildcards.
	mustWrite(t, s, func(q store.Q) error {
		return q.CreateItem(ctx, &model.Item{ID: model.NewID(), UserID: u.ID, Name: ".resource/xyz", Content: []byte("r"), ContentSize: 1, CreatedTime: 1, UpdatedTime: 1})
	})
	metas, err := s.Read().ItemMetasByPrefix(ctx, u.ID, ".resource/", 10, 0)
	if err != nil || len(metas) != 1 || metas[0].Name != ".resource/xyz" {
		t.Fatalf("prefix listing: %+v err=%v", metas, err)
	}
	if metas, _ := s.Read().ItemMetasByPrefix(ctx, u.ID, "%", 10, 0); len(metas) != 0 {
		t.Fatalf("wildcard must be escaped, got %d rows", len(metas))
	}

	all, err := s.Read().ListItemMetas(ctx, u.ID)
	if err != nil || len(all) != 2 {
		t.Fatalf("ListItemMetas: %+v err=%v", all, err)
	}

	mustWrite(t, s, func(q store.Q) error {
		it.Content = []byte("updated")
		it.ContentSize = 7
		it.UpdatedTime = 2
		return q.UpdateItem(ctx, it)
	})
	updated, err := s.Read().ItemByName(ctx, u.ID, it.Name)
	if err != nil || updated == nil || string(updated.Content) != "updated" {
		t.Fatalf("update not persisted: %+v err=%v", updated, err)
	}

	mustWrite(t, s, func(q store.Q) error { return q.DeleteItem(ctx, u.ID, it.Name) })
	if got, _ := s.Read().ItemByName(ctx, u.ID, it.Name); got != nil {
		t.Fatal("item should be deleted")
	}
}

func testChangesOrderingAndPrune(t *testing.T, s store.Store) {
	ctx := context.Background()
	u := testUser(t, s)

	ids := make([]string, 4)
	for i := range ids {
		ids[i] = model.NewID()
	}
	// item A: create then two updates; item B: create.
	seq := []model.Change{
		{ID: ids[0], UserID: u.ID, ItemID: "A", ItemName: "a.md", Type: model.ChangeCreate, CreatedTime: 10},
		{ID: ids[1], UserID: u.ID, ItemID: "A", ItemName: "a.md", Type: model.ChangeUpdate, CreatedTime: 20},
		{ID: ids[2], UserID: u.ID, ItemID: "A", ItemName: "a.md", Type: model.ChangeUpdate, CreatedTime: 30},
		{ID: ids[3], UserID: u.ID, ItemID: "B", ItemName: "b.md", Type: model.ChangeCreate, CreatedTime: 40},
	}
	for i := range seq {
		c := seq[i]
		mustWrite(t, s, func(q store.Q) error { return q.InsertChange(ctx, &c) })
	}

	first, err := s.Read().ChangeByID(ctx, ids[0])
	if err != nil || first == nil || first.Counter == 0 {
		t.Fatalf("ChangeByID: %+v err=%v", first, err)
	}
	page, err := s.Read().ChangesAfter(ctx, u.ID, first.Counter, 10)
	if err != nil || len(page) != 3 || page[0].ID != ids[1] || page[2].ID != ids[3] {
		t.Fatalf("ChangesAfter ordering wrong: %+v err=%v", page, err)
	}

	var pruned int64
	mustWrite(t, s, func(q store.Q) error {
		var err error
		pruned, err = q.PruneSupersededChanges(ctx, 25)
		return err
	})
	// Only the update at t=20 qualifies (older than 25 AND superseded).
	if pruned != 1 {
		t.Fatalf("pruned = %d, want 1", pruned)
	}
	if c, _ := s.Read().ChangeByID(ctx, ids[2]); c == nil {
		t.Fatal("latest update must survive prune")
	}
	if c, _ := s.Read().ChangeByID(ctx, ids[0]); c == nil {
		t.Fatal("create rows must survive prune")
	}
}

func testLocksUpsertAndExpiry(t *testing.T, s store.Store) {
	ctx := context.Background()
	u := testUser(t, s)

	l := &model.Lock{ID: model.NewID(), UserID: u.ID, Type: model.LockSync, ClientType: model.ClientDesktop, ClientID: "c1", UpdatedTime: 100}
	mustWrite(t, s, func(q store.Q) error { return q.UpsertLock(ctx, l) })

	// Refresh keeps the original id but bumps the time.
	l2 := *l
	l2.ID = model.NewID()
	l2.UpdatedTime = 200
	mustWrite(t, s, func(q store.Q) error { return q.UpsertLock(ctx, &l2) })

	locks, err := s.Read().Locks(ctx, u.ID, 150)
	if err != nil || len(locks) != 1 {
		t.Fatalf("locks: %+v err=%v", locks, err)
	}
	if locks[0].ID != l.ID || locks[0].UpdatedTime != 200 {
		t.Fatalf("upsert must keep original id and refresh time: %+v", locks[0])
	}

	if locks, _ := s.Read().Locks(ctx, u.ID, 300); len(locks) != 0 {
		t.Fatal("expired locks must be filtered by activeSince")
	}

	// DeleteLocksBefore removes stale locks for other client ids without
	// touching the one still active.
	l3 := &model.Lock{ID: model.NewID(), UserID: u.ID, Type: model.LockSync, ClientType: model.ClientMobile, ClientID: "c2", UpdatedTime: 50}
	mustWrite(t, s, func(q store.Q) error { return q.UpsertLock(ctx, l3) })
	mustWrite(t, s, func(q store.Q) error { return q.DeleteLocksBefore(ctx, u.ID, 100) })
	if locks, _ := s.Read().Locks(ctx, u.ID, 0); len(locks) != 1 || locks[0].ClientID != "c1" {
		t.Fatalf("DeleteLocksBefore should only remove the stale lock: %+v", locks)
	}

	mustWrite(t, s, func(q store.Q) error {
		return q.DeleteLock(ctx, u.ID, model.LockSync, model.ClientDesktop, "c1")
	})
	if locks, _ := s.Read().Locks(ctx, u.ID, 0); len(locks) != 0 {
		t.Fatal("lock should be deleted")
	}
}

func testWriteTxRollback(t *testing.T, s store.Store) {
	ctx := context.Background()
	u := testUser(t, s)

	boom := errors.New("boom")
	err := s.WriteTx(ctx, func(q store.Q) error {
		if err := q.CreateItem(ctx, &model.Item{ID: model.NewID(), UserID: u.ID, Name: "x.bin", Content: []byte("x"), ContentSize: 1, CreatedTime: 1, UpdatedTime: 1}); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
	if it, _ := s.Read().ItemByName(ctx, u.ID, "x.bin"); it != nil {
		t.Fatal("rollback failed: item persisted")
	}
}
