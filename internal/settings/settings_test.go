package settings

import (
	"context"
	"path/filepath"
	"testing"

	"curtisanalytical.com/noplin/internal/db"
	"curtisanalytical.com/noplin/internal/store"
	"curtisanalytical.com/noplin/internal/store/sqldb"
)

func newStore(t *testing.T) store.Store {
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

func TestPrecedenceAndLiveToggle(t *testing.T) {
	st := newStore(t)
	svc := NewService(st)
	ctx := context.Background()

	// No DB row: the config default wins.
	if svc.Bool("feature.smtp", true) != true {
		t.Fatal("unset key should return the supplied default (true)")
	}
	if svc.Bool("feature.smtp", false) != false {
		t.Fatal("unset key should return the supplied default (false)")
	}

	// A DB override wins over the default, effective immediately (write reloads).
	if err := svc.SetBool(ctx, "feature.smtp", false); err != nil {
		t.Fatal(err)
	}
	if svc.Bool("feature.smtp", true) != false {
		t.Fatal("DB override (false) must win over config default (true)")
	}
	if _, fromDB := svc.Lookup("feature.smtp"); !fromDB {
		t.Fatal("Lookup should report the key as coming from the DB")
	}

	// Toggling back on takes effect live.
	if err := svc.SetBool(ctx, "feature.smtp", true); err != nil {
		t.Fatal(err)
	}
	if svc.Bool("feature.smtp", false) != true {
		t.Fatal("live toggle to true not reflected")
	}

	// Delete reverts to the config default.
	if err := svc.Delete(ctx, "feature.smtp"); err != nil {
		t.Fatal(err)
	}
	if _, fromDB := svc.Lookup("feature.smtp"); fromDB {
		t.Fatal("after delete the key should no longer come from the DB")
	}
	if svc.Bool("feature.smtp", true) != true {
		t.Fatal("after delete the config default should apply")
	}
}

func TestIntGetter(t *testing.T) {
	st := newStore(t)
	svc := NewService(st)
	if svc.Int(QuotaDefaultMaxTotalSize, 999) != 999 {
		t.Fatal("unset int should return default")
	}
	if err := svc.SetInt(context.Background(), QuotaDefaultMaxTotalSize, 12345); err != nil {
		t.Fatal(err)
	}
	if svc.Int(QuotaDefaultMaxTotalSize, 0) != 12345 {
		t.Fatal("int override not applied")
	}
}

// TestCacheInvalidation verifies reads are cached and Reload picks up an
// out-of-band change written directly to the store.
func TestCacheInvalidation(t *testing.T) {
	st := newStore(t)
	svc := NewService(st)
	ctx := context.Background()

	// Prime the cache with an empty snapshot.
	if svc.Bool("feature.metrics", false) != false {
		t.Fatal("expected default false")
	}
	// Write directly to the store, bypassing the service (simulating another
	// process). The cached snapshot must still show the default until refresh.
	if err := st.WriteTx(ctx, func(q store.Q) error {
		return q.SettingSet(ctx, "feature.metrics", "true", 1)
	}); err != nil {
		t.Fatal(err)
	}
	if svc.Bool("feature.metrics", false) != false {
		t.Fatal("cached snapshot should not yet see the out-of-band write")
	}
	svc.Reload()
	if svc.Bool("feature.metrics", false) != true {
		t.Fatal("Reload should pick up the out-of-band write")
	}
}
