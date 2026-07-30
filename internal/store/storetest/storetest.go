// Package storetest is a backend-agnostic conformance suite for
// store.Store. Each backend package (e.g. internal/store/sqldb) provides a
// factory that builds a fresh, empty store.Store against its target
// database, and calls storetest.RunConformance to exercise every store.Q
// method the same way regardless of the underlying driver.
package storetest

import (
	"bytes"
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
	t.Run("ItemMetasByJopParent", func(t *testing.T) { testItemMetasByJopParent(t, newStore(t)) })
	t.Run("ChangesOrderingAndPrune", func(t *testing.T) { testChangesOrderingAndPrune(t, newStore(t)) })
	t.Run("LocksUpsertAndExpiry", func(t *testing.T) { testLocksUpsertAndExpiry(t, newStore(t)) })
	t.Run("WriteTxRollback", func(t *testing.T) { testWriteTxRollback(t, newStore(t)) })
	t.Run("Sharing", func(t *testing.T) { testSharing(t, newStore(t)) })
	t.Run("SharingExtensions", func(t *testing.T) { testSharingExtensions(t, newStore(t)) })
	t.Run("TwoFAColumns", func(t *testing.T) { testTwoFAColumns(t, newStore(t)) })
	t.Run("RecoveryCodes", func(t *testing.T) { testRecoveryCodes(t, newStore(t)) })
	t.Run("PasswordResetTokens", func(t *testing.T) { testPasswordResetTokens(t, newStore(t)) })
	t.Run("Settings", func(t *testing.T) { testSettings(t, newStore(t)) })
	t.Run("SettingBlobs", func(t *testing.T) { testSettingBlobs(t, newStore(t)) })
	t.Run("AuditLog", func(t *testing.T) { testAuditLog(t, newStore(t)) })
	t.Run("AuditTrim", func(t *testing.T) { testAuditTrim(t, newStore(t)) })
	t.Run("QuotaColumns", func(t *testing.T) { testQuotaColumns(t, newStore(t)) })
	t.Run("ConsumeTOTPStep", func(t *testing.T) { testConsumeTOTPStep(t, newStore(t)) })
}

// testSettings round-trips the settings table (get/all/set/delete).
func testSettings(t *testing.T, s store.Store) {
	ctx := context.Background()
	if _, ok, err := s.Read().SettingGet(ctx, "feature.x"); err != nil || ok {
		t.Fatalf("absent setting should be (_, false, nil), got ok=%v err=%v", ok, err)
	}
	mustWrite(t, s, func(q store.Q) error { return q.SettingSet(ctx, "feature.x", "true", 10) })
	mustWrite(t, s, func(q store.Q) error { return q.SettingSet(ctx, "quota.default", "42", 10) })
	v, ok, err := s.Read().SettingGet(ctx, "feature.x")
	if err != nil || !ok || v != "true" {
		t.Fatalf("SettingGet feature.x = %q ok=%v err=%v", v, ok, err)
	}
	// Update in place.
	mustWrite(t, s, func(q store.Q) error { return q.SettingSet(ctx, "feature.x", "false", 20) })
	v, _, _ = s.Read().SettingGet(ctx, "feature.x")
	if v != "false" {
		t.Fatalf("SettingSet did not update in place, got %q", v)
	}
	all, err := s.Read().SettingAll(ctx)
	if err != nil || len(all) != 2 || all["feature.x"] != "false" || all["quota.default"] != "42" {
		t.Fatalf("SettingAll = %v err=%v", all, err)
	}
	mustWrite(t, s, func(q store.Q) error { return q.SettingDelete(ctx, "feature.x") })
	if _, ok, _ := s.Read().SettingGet(ctx, "feature.x"); ok {
		t.Fatal("SettingDelete did not remove the key")
	}
	// Deleting a missing key is a no-op.
	mustWrite(t, s, func(q store.Q) error { return q.SettingDelete(ctx, "feature.x") })
}

// testSettingBlobs round-trips a large binary value through setting_blobs,
// including NUL and 0xFF bytes that would corrupt a TEXT column, then checks
// overwrite and not-found semantics (absent key and post-delete), and finally
// the metadata-only prefix listing.
func testSettingBlobs(t *testing.T, s store.Store) {
	ctx := context.Background()

	if b, err := s.Read().SettingBlobGet(ctx, "branding.logo"); err != nil || b != nil {
		t.Fatalf("unknown key should be (nil, nil), got %+v err=%v", b, err)
	}

	// ~100KB payload with a repeating pattern that includes NUL and 0xFF, the
	// two byte values most likely to trip a charset-aware TEXT column.
	content := make([]byte, 100*1024)
	for i := range content {
		switch i % 4 {
		case 0:
			content[i] = 0x00
		case 1:
			content[i] = 0xFF
		default:
			content[i] = byte(i)
		}
	}
	mustWrite(t, s, func(q store.Q) error {
		return q.SettingBlobSet(ctx, &model.SettingBlob{
			Key: "branding.logo", Mime: "image/png", Content: content, UpdatedTime: 10,
		})
	})
	got, err := s.Read().SettingBlobGet(ctx, "branding.logo")
	if err != nil || got == nil {
		t.Fatalf("SettingBlobGet after set: %+v err=%v", got, err)
	}
	if got.Mime != "image/png" || got.UpdatedTime != 10 || !bytes.Equal(got.Content, content) {
		t.Fatalf("SettingBlobGet round-trip mismatch: mime=%q updated=%d len=%d", got.Mime, got.UpdatedTime, len(got.Content))
	}

	// Overwrite with a different mime and (smaller) content.
	newContent := []byte("\x00favicon bytes\xff")
	mustWrite(t, s, func(q store.Q) error {
		return q.SettingBlobSet(ctx, &model.SettingBlob{
			Key: "branding.logo", Mime: "image/x-icon", Content: newContent, UpdatedTime: 20,
		})
	})
	got, err = s.Read().SettingBlobGet(ctx, "branding.logo")
	if err != nil || got == nil || got.Mime != "image/x-icon" || got.UpdatedTime != 20 || !bytes.Equal(got.Content, newContent) {
		t.Fatalf("SettingBlobGet after overwrite: %+v err=%v", got, err)
	}

	mustWrite(t, s, func(q store.Q) error { return q.SettingBlobDelete(ctx, "branding.logo") })
	if b, err := s.Read().SettingBlobGet(ctx, "branding.logo"); err != nil || b != nil {
		t.Fatalf("get-after-delete should be (nil, nil), got %+v err=%v", b, err)
	}
	// Deleting a missing key is a no-op.
	mustWrite(t, s, func(q store.Q) error { return q.SettingBlobDelete(ctx, "branding.logo") })

	// Prefix listing returns metadata only (Content nil), filtered to the
	// prefix and ordered by key ascending.
	seed := []model.SettingBlob{
		{Key: "branding.logo.1", Mime: "image/png", Content: []byte("l1"), UpdatedTime: 30},
		{Key: "branding.logo.3", Mime: "image/webp", Content: []byte("l3"), UpdatedTime: 40},
		{Key: "branding.favicon.1", Mime: "image/x-icon", Content: []byte("f1"), UpdatedTime: 50},
	}
	for i := range seed {
		b := seed[i]
		mustWrite(t, s, func(q store.Q) error { return q.SettingBlobSet(ctx, &b) })
	}
	list, err := s.Read().SettingBlobList(ctx, "branding.logo.")
	if err != nil || len(list) != 2 {
		t.Fatalf("SettingBlobList = %+v err=%v, want exactly 2", list, err)
	}
	if list[0].Key != "branding.logo.1" || list[1].Key != "branding.logo.3" {
		t.Fatalf("SettingBlobList order = [%q, %q], want [branding.logo.1, branding.logo.3]", list[0].Key, list[1].Key)
	}
	if list[0].Content != nil || list[1].Content != nil {
		t.Fatal("SettingBlobList must leave Content nil")
	}
	if list[0].Mime != "image/png" || list[0].UpdatedTime != 30 ||
		list[1].Mime != "image/webp" || list[1].UpdatedTime != 40 {
		t.Fatalf("SettingBlobList metadata mismatch: %+v", list)
	}
	// An unmatched prefix lists empty.
	if none, err := s.Read().SettingBlobList(ctx, "branding.banner."); err != nil || len(none) != 0 {
		t.Fatalf("unmatched prefix should list empty, got %+v err=%v", none, err)
	}
}

// testAuditLog exercises append + filtered, paginated query.
func testAuditLog(t *testing.T, s store.Store) {
	ctx := context.Background()
	entries := []model.AuditEntry{
		{ActorUserID: "u1", ActorEmail: "a@x", Action: "login.success", Target: "web", IP: "1.1.1.1", CreatedTime: 100},
		{ActorUserID: "u1", ActorEmail: "a@x", Action: "login.failure", Target: "web", IP: "1.1.1.1", CreatedTime: 200},
		{ActorUserID: "u2", ActorEmail: "b@x", Action: "login.success", Target: "api", IP: "2.2.2.2", CreatedTime: 300},
	}
	for i := range entries {
		e := entries[i]
		mustWrite(t, s, func(q store.Q) error { return q.AppendAudit(ctx, &e) })
	}
	// Newest first, no filter.
	all, err := s.Read().AuditPage(ctx, store.AuditFilter{Limit: 10})
	if err != nil || len(all) != 3 || all[0].CreatedTime != 300 {
		t.Fatalf("AuditPage all = %+v err=%v", all, err)
	}
	// Filter by action.
	byAction, _ := s.Read().AuditPage(ctx, store.AuditFilter{Action: "login.success", Limit: 10})
	if len(byAction) != 2 {
		t.Fatalf("filter by action: want 2, got %d", len(byAction))
	}
	// Filter by actor (email or user id).
	byActor, _ := s.Read().AuditPage(ctx, store.AuditFilter{Actor: "u1", Limit: 10})
	if len(byActor) != 2 {
		t.Fatalf("filter by actor id: want 2, got %d", len(byActor))
	}
	byEmail, _ := s.Read().AuditPage(ctx, store.AuditFilter{Actor: "b@x", Limit: 10})
	if len(byEmail) != 1 {
		t.Fatalf("filter by actor email: want 1, got %d", len(byEmail))
	}
	// Keyset pagination: first page of 2, then before cursor.
	page1, _ := s.Read().AuditPage(ctx, store.AuditFilter{Limit: 2})
	if len(page1) != 2 {
		t.Fatalf("page1 want 2, got %d", len(page1))
	}
	page2, _ := s.Read().AuditPage(ctx, store.AuditFilter{Limit: 2, BeforeID: page1[len(page1)-1].ID})
	if len(page2) != 1 || page2[0].CreatedTime != 100 {
		t.Fatalf("page2 = %+v", page2)
	}
}

// testAuditTrim exercises the export cursor and the doubly-bounded delete.
func testAuditTrim(t *testing.T, s store.Store) {
	ctx := context.Background()
	// Five rows: three older than cutoff 500, two newer.
	for _, ct := range []int64{100, 200, 300, 500, 900} {
		e := model.AuditEntry{ActorUserID: "u1", Action: "login.success", CreatedTime: ct}
		mustWrite(t, s, func(q store.Q) error { return q.AppendAudit(ctx, &e) })
	}

	// Cursor walk in batches of 2: id-ascending, only rows < cutoff.
	old1, err := s.Read().AuditBefore(ctx, 500, 0, 2)
	if err != nil || len(old1) != 2 || old1[0].CreatedTime != 100 || old1[1].CreatedTime != 200 {
		t.Fatalf("AuditBefore batch1 = %+v err=%v", old1, err)
	}
	if old1[0].ID >= old1[1].ID {
		t.Fatalf("cursor not id-ascending: %+v", old1)
	}
	old2, err := s.Read().AuditBefore(ctx, 500, old1[1].ID, 2)
	if err != nil || len(old2) != 1 || old2[0].CreatedTime != 300 {
		t.Fatalf("AuditBefore batch2 = %+v err=%v", old2, err)
	}
	if rest, _ := s.Read().AuditBefore(ctx, 500, old2[0].ID, 2); len(rest) != 0 {
		t.Fatalf("cursor exhausted, got %+v", rest)
	}
	maxID := old2[0].ID

	// A row appended mid-export with a backdated time but a higher id must
	// survive the delete: the maxID bound protects it.
	late := model.AuditEntry{ActorUserID: "u1", Action: "login.success", CreatedTime: 150}
	mustWrite(t, s, func(q store.Q) error { return q.AppendAudit(ctx, &late) })

	var n int64
	mustWrite(t, s, func(q store.Q) error {
		var derr error
		n, derr = q.DeleteAuditBefore(ctx, 500, maxID)
		return derr
	})
	if n != 3 {
		t.Fatalf("DeleteAuditBefore count = %d, want 3", n)
	}
	left, err := s.Read().AuditPage(ctx, store.AuditFilter{Limit: 10})
	if err != nil || len(left) != 3 {
		t.Fatalf("survivors = %+v err=%v", left, err)
	}
	for _, e := range left {
		if e.CreatedTime < 500 && e.ID <= maxID {
			t.Fatalf("row should have been deleted: %+v", e)
		}
	}
}

// testQuotaColumns round-trips max_total_size and the maintained total_size.
func testQuotaColumns(t *testing.T, s store.Store) {
	ctx := context.Background()
	u := testUser(t, s)
	if u.MaxTotalSize != 0 || u.TotalSize != 0 {
		t.Fatalf("new user should default to zero quota/usage: %+v", u)
	}
	mustWrite(t, s, func(q store.Q) error {
		u.MaxTotalSize = 1000
		u.UpdatedTime = 2
		return q.UpdateUser(ctx, u)
	})
	mustWrite(t, s, func(q store.Q) error { return q.AddUserTotalSize(ctx, u.ID, 250) })
	mustWrite(t, s, func(q store.Q) error { return q.AddUserTotalSize(ctx, u.ID, 100) })
	got, _ := s.Read().UserByID(ctx, u.ID)
	if got.MaxTotalSize != 1000 || got.TotalSize != 350 {
		t.Fatalf("quota columns = max %d total %d, want 1000/350", got.MaxTotalSize, got.TotalSize)
	}
	mustWrite(t, s, func(q store.Q) error { return q.AddUserTotalSize(ctx, u.ID, -350) })
	got, _ = s.Read().UserByID(ctx, u.ID)
	if got.TotalSize != 0 {
		t.Fatalf("total_size should return to 0, got %d", got.TotalSize)
	}

	// ChargeUserTotalSize enforces the ceiling in SQL. The predicate and the
	// RowsAffected semantics are dialect-sensitive, so this runs against
	// sqlite, postgres and mysql alike.
	var applied bool
	mustWrite(t, s, func(q store.Q) (err error) {
		applied, err = q.ChargeUserTotalSize(ctx, u.ID, 600, 1000)
		return err
	})
	if !applied {
		t.Fatal("charge within the limit should apply")
	}
	mustWrite(t, s, func(q store.Q) (err error) {
		applied, err = q.ChargeUserTotalSize(ctx, u.ID, 600, 1000)
		return err
	})
	if applied {
		t.Fatal("charge crossing the limit should be refused")
	}
	got, _ = s.Read().UserByID(ctx, u.ID)
	if got.TotalSize != 600 {
		t.Fatalf("refused charge must not change total_size: got %d, want 600", got.TotalSize)
	}
	// Exactly reaching the limit is allowed (<=, not <).
	mustWrite(t, s, func(q store.Q) (err error) {
		applied, err = q.ChargeUserTotalSize(ctx, u.ID, 400, 1000)
		return err
	})
	if !applied {
		t.Fatal("charge landing exactly on the limit should apply")
	}
	// limit == 0 means unlimited.
	mustWrite(t, s, func(q store.Q) (err error) {
		applied, err = q.ChargeUserTotalSize(ctx, u.ID, 1<<20, 0)
		return err
	})
	if !applied {
		t.Fatal("limit 0 means unlimited and must always apply")
	}
	// A charge against a nonexistent user affects no rows.
	mustWrite(t, s, func(q store.Q) (err error) {
		applied, err = q.ChargeUserTotalSize(ctx, "no-such-user", 1, 0)
		return err
	})
	if applied {
		t.Fatal("charge against a missing user should report not-applied")
	}
}

// testConsumeTOTPStep pins the TOTP replay guard's compare-and-set semantics
// across dialects (RowsAffected on a no-op UPDATE differs between engines).
func testConsumeTOTPStep(t *testing.T, s store.Store) {
	ctx := context.Background()
	u := testUser(t, s)

	var ok bool
	consume := func(step int64) bool {
		mustWrite(t, s, func(q store.Q) (err error) {
			ok, err = q.ConsumeTOTPStep(ctx, u.ID, step)
			return err
		})
		return ok
	}
	// Realistic step magnitudes (unix seconds / 30).
	const now = int64(59_500_000)
	if !consume(now) {
		t.Fatal("first consumption of a step should apply")
	}
	if consume(now) {
		t.Fatal("replaying the same step must be refused")
	}
	if consume(now - 1) {
		t.Fatal("an older step (clock-skew replay) must be refused")
	}
	if !consume(now + 1) {
		t.Fatal("a newer step should apply")
	}

	// Clock-jump self-heal: a stored step far in the FUTURE (left behind by a
	// server whose clock was ahead) must not lock the user out permanently
	// once the clock is corrected.
	mustWrite(t, s, func(q store.Q) (err error) {
		_, err = q.ConsumeTOTPStep(ctx, u.ID, now+100_000)
		return err
	})
	if !consume(now + 2) {
		t.Fatal("a stored step implausibly far ahead should be treated as clock-jump garbage, not a replay")
	}
	// ...but the slack must not open a replay window for adjacent steps.
	if consume(now + 1) {
		t.Fatal("the self-heal slack must not permit replaying a recent step")
	}
}

// testTwoFAColumns round-trips the TOTP fields added to users.
func testTwoFAColumns(t *testing.T, s store.Store) {
	ctx := context.Background()
	u := testUser(t, s)
	if u.TOTPSecret != "" || u.TOTPEnabled || u.TOTPRequired {
		t.Fatalf("new user should default to no 2FA: %+v", u)
	}
	mustWrite(t, s, func(q store.Q) error {
		u.TOTPSecret = "encrypted-secret"
		u.TOTPEnabled = true
		u.TOTPRequired = true
		u.UpdatedTime = 2
		return q.UpdateUser(ctx, u)
	})
	got, _ := s.Read().UserByID(ctx, u.ID)
	if got.TOTPSecret != "encrypted-secret" || !got.TOTPEnabled || !got.TOTPRequired {
		t.Fatalf("2FA columns not persisted: %+v", got)
	}
}

func testRecoveryCodes(t *testing.T, s store.Store) {
	ctx := context.Background()
	u := testUser(t, s)

	codes := []model.RecoveryCode{
		{ID: model.NewID(), UserID: u.ID, CodeHash: "h1", CreatedTime: 1},
		{ID: model.NewID(), UserID: u.ID, CodeHash: "h2", CreatedTime: 1},
	}
	mustWrite(t, s, func(q store.Q) error { return q.CreateRecoveryCodes(ctx, codes) })

	got, err := s.Read().RecoveryCodesByUser(ctx, u.ID)
	if err != nil || len(got) != 2 {
		t.Fatalf("RecoveryCodesByUser = %v err=%v, want 2", got, err)
	}

	mustWrite(t, s, func(q store.Q) error { return q.MarkRecoveryCodeUsed(ctx, codes[0].ID) })
	got, _ = s.Read().RecoveryCodesByUser(ctx, u.ID)
	usedCount := 0
	for _, c := range got {
		if c.Used {
			usedCount++
		}
	}
	if usedCount != 1 {
		t.Fatalf("expected exactly 1 used code, got %d", usedCount)
	}

	mustWrite(t, s, func(q store.Q) error { return q.DeleteRecoveryCodesByUser(ctx, u.ID) })
	if got, _ := s.Read().RecoveryCodesByUser(ctx, u.ID); len(got) != 0 {
		t.Fatalf("codes should be gone, got %d", len(got))
	}
}

func testPasswordResetTokens(t *testing.T, s store.Store) {
	ctx := context.Background()
	u := testUser(t, s)

	tok := &model.PasswordResetToken{
		ID: model.NewID(), UserID: u.ID, TokenHash: "abc123",
		ExpiresTime: 1000, CreatedTime: 1,
	}
	mustWrite(t, s, func(q store.Q) error { return q.CreatePasswordResetToken(ctx, tok) })

	got, err := s.Read().PasswordResetTokenByHash(ctx, "abc123")
	if err != nil || got == nil || got.UserID != u.ID {
		t.Fatalf("PasswordResetTokenByHash = %+v err=%v", got, err)
	}
	if missing, _ := s.Read().PasswordResetTokenByHash(ctx, "nope"); missing != nil {
		t.Fatal("unknown token hash should be nil")
	}

	mustWrite(t, s, func(q store.Q) error { return q.MarkPasswordResetTokenUsed(ctx, tok.ID) })
	got, _ = s.Read().PasswordResetTokenByHash(ctx, "abc123")
	if got == nil || !got.Used {
		t.Fatalf("token should be marked used: %+v", got)
	}

	mustWrite(t, s, func(q store.Q) error { return q.DeletePasswordResetTokensByUser(ctx, u.ID) })
	if got, _ := s.Read().PasswordResetTokenByHash(ctx, "abc123"); got != nil {
		t.Fatal("token should be deleted")
	}
}

func mustWrite(t *testing.T, s store.Store, fn func(store.Q) error) {
	t.Helper()
	if err := s.WriteTx(context.Background(), fn); err != nil {
		t.Fatal(err)
	}
}

func testUser(t *testing.T, s store.Store) *model.User {
	return testUserEmail(t, s, "a@example.com")
}

func testUserEmail(t *testing.T, s store.Store, email string) *model.User {
	t.Helper()
	u := &model.User{
		ID: model.NewID(), Email: email, PasswordHash: "x",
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
		u.MustChangePassword = true
		u.MaxNoteWidth = 1440
		u.UpdatedTime = 2
		return q.UpdateUser(ctx, u)
	})
	got, _ = s.Read().UserByID(ctx, u.ID)
	if got.Enabled {
		t.Fatal("update not persisted")
	}
	if !got.MustChangePassword || got.MaxNoteWidth != 1440 {
		t.Fatalf("password-policy columns not persisted: %+v", got)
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
	mustWrite(t, s, func(q store.Q) error {
		if err := q.CreateItem(ctx, it); err != nil {
			return err
		}
		_, err := q.CreateUserItem(ctx, u.ID, it.ID, 1)
		return err
	})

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
	resID := model.NewID()
	mustWrite(t, s, func(q store.Q) error {
		if err := q.CreateItem(ctx, &model.Item{ID: resID, UserID: u.ID, Name: ".resource/xyz", Content: []byte("r"), ContentSize: 1, CreatedTime: 1, UpdatedTime: 1}); err != nil {
			return err
		}
		_, err := q.CreateUserItem(ctx, u.ID, resID, 1)
		return err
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

	mustWrite(t, s, func(q store.Q) error {
		if err := q.DeleteItemByID(ctx, it.ID); err != nil {
			return err
		}
		return q.DeleteUserItemsByItem(ctx, it.ID)
	})
	if got, _ := s.Read().ItemByName(ctx, u.ID, it.Name); got != nil {
		t.Fatal("item should be deleted")
	}
}

// testItemMetasByJopParent exercises the parent-scoped child listing: it
// returns an owner's children under a folder, filters by parent, hides items
// from a second user with no grant, and surfaces a share-granted item.
func testItemMetasByJopParent(t *testing.T, s store.Store) {
	ctx := context.Background()
	owner := testUser(t, s)
	other := testUserEmail(t, s, "other-"+model.NewID()+"@t.local")

	folderJopID := model.NewID()
	otherFolderJopID := model.NewID()

	// Two notes under folderJopID and one under a different parent, all owned.
	mkItem := func(parent string) *model.Item {
		id := model.NewID()
		return &model.Item{ID: id, UserID: owner.ID, Name: id + ".md",
			Content: []byte("x"), ContentSize: 1, JopID: id, JopParentID: parent,
			JopType: model.JopNote, CreatedTime: 1, UpdatedTime: 1}
	}
	childA := mkItem(folderJopID)
	childB := mkItem(folderJopID)
	elsewhere := mkItem(otherFolderJopID)
	mustWrite(t, s, func(q store.Q) error {
		for _, it := range []*model.Item{childA, childB, elsewhere} {
			if err := q.CreateItem(ctx, it); err != nil {
				return err
			}
			if _, err := q.CreateUserItem(ctx, owner.ID, it.ID, 1); err != nil {
				return err
			}
		}
		return nil
	})

	// Owner sees both children under folderJopID, ordered by name, and nothing
	// leaks from the other parent.
	kids, err := s.Read().ItemMetasByJopParent(ctx, owner.ID, folderJopID)
	if err != nil || len(kids) != 2 {
		t.Fatalf("owner children = %+v err=%v, want 2", kids, err)
	}
	for _, k := range kids {
		if k.JopParentID != folderJopID {
			t.Fatalf("parent filter leaked: %+v", k)
		}
		if len(k.Content) != 0 {
			t.Fatalf("meta should omit content: %+v", k)
		}
	}
	if kids[0].Name > kids[1].Name {
		t.Fatalf("children not ordered by name: %q, %q", kids[0].Name, kids[1].Name)
	}

	// A second user with no user_items grant sees nothing under the folder.
	if got, _ := s.Read().ItemMetasByJopParent(ctx, other.ID, folderJopID); len(got) != 0 {
		t.Fatalf("ungranted user should see no children, got %d", len(got))
	}

	// Grant childA to the other user; now they see exactly that one.
	mustWrite(t, s, func(q store.Q) error {
		_, err := q.CreateUserItem(ctx, other.ID, childA.ID, 1)
		return err
	})
	got, err := s.Read().ItemMetasByJopParent(ctx, other.ID, folderJopID)
	if err != nil || len(got) != 1 || got[0].JopID != childA.JopID {
		t.Fatalf("share-granted user children = %+v err=%v, want childA only", got, err)
	}
}

// testSharing exercises the user_items / shares / share_users / key_values
// methods added for the fan-out model.
func testSharing(t *testing.T, s store.Store) {
	ctx := context.Background()
	owner := testUser(t, s)
	recipient := testUserEmail(t, s, "recipient-"+model.NewID()+"@t.local")

	// An item owned by owner, granted to recipient via user_items.
	itemID := model.NewID()
	mustWrite(t, s, func(q store.Q) error {
		if err := q.CreateItem(ctx, &model.Item{ID: itemID, UserID: owner.ID,
			Name: model.NewID() + ".md", Content: []byte("x"), ContentSize: 1,
			JopShareID: "share1", JopType: model.JopNote, CreatedTime: 1, UpdatedTime: 1}); err != nil {
			return err
		}
		if _, err := q.CreateUserItem(ctx, owner.ID, itemID, 1); err != nil {
			return err
		}
		created, err := q.CreateUserItem(ctx, recipient.ID, itemID, 1)
		if err != nil || !created {
			t.Fatalf("first grant should be created=true (err=%v)", err)
		}
		// Idempotent re-grant.
		created, err = q.CreateUserItem(ctx, recipient.ID, itemID, 1)
		if err != nil || created {
			t.Fatalf("re-grant should be created=false (err=%v)", err)
		}
		return nil
	})

	ids, err := s.Read().UserIDsByItem(ctx, itemID)
	if err != nil || len(ids) != 2 {
		t.Fatalf("UserIDsByItem = %v err=%v, want 2", ids, err)
	}
	if ok, _ := s.Read().UserItemExists(ctx, recipient.ID, itemID); !ok {
		t.Fatal("recipient should have access")
	}
	// Recipient sees the item through the access join.
	if got, _ := s.Read().ItemMetasByJopType(ctx, recipient.ID, model.JopNote); len(got) != 1 {
		t.Fatalf("recipient should see 1 shared note, got %d", len(got))
	}
	if metas, _ := s.Read().ItemMetasByShareID(ctx, "share1"); len(metas) != 1 {
		t.Fatalf("ItemMetasByShareID = %d, want 1", len(metas))
	}

	// Share + share_user round-trip.
	sh := &model.Share{ID: model.NewID(), OwnerID: owner.ID, ItemID: itemID,
		Type: model.ShareFolder, FolderID: "fold1", CreatedTime: 1, UpdatedTime: 1}
	mustWrite(t, s, func(q store.Q) error { return q.CreateShare(ctx, sh) })
	if got, _ := s.Read().ShareByFolder(ctx, owner.ID, "fold1"); got == nil || got.ID != sh.ID {
		t.Fatal("ShareByFolder failed")
	}
	su := &model.ShareUser{ID: model.NewID(), ShareID: sh.ID, UserID: recipient.ID,
		Status: model.ShareAccepted, CanWrite: true, CreatedTime: 1, UpdatedTime: 1}
	mustWrite(t, s, func(q store.Q) error { return q.CreateShareUser(ctx, su) })
	accepted, _ := s.Read().AcceptedShareUserIDs(ctx, sh.ID)
	if len(accepted) != 1 || accepted[0] != recipient.ID {
		t.Fatalf("AcceptedShareUserIDs = %v", accepted)
	}

	// Revoke access.
	mustWrite(t, s, func(q store.Q) error {
		deleted, err := q.DeleteUserItem(ctx, recipient.ID, itemID)
		if err != nil || !deleted {
			t.Fatalf("revoke should delete (err=%v)", err)
		}
		return nil
	})
	if got, _ := s.Read().ItemMetaByName(ctx, recipient.ID, ""); got != nil {
		_ = got // recipient can no longer see it; specific name checked above
	}
	if ok, _ := s.Read().UserItemExists(ctx, recipient.ID, itemID); ok {
		t.Fatal("recipient access should be revoked")
	}

	// key_values round-trip.
	mustWrite(t, s, func(q store.Q) error { return q.KVSet(ctx, "k1", "v1", 1) })
	if v, ok, _ := s.Read().KVGet(ctx, "k1"); !ok || v != "v1" {
		t.Fatalf("KVGet = %q,%v", v, ok)
	}
	mustWrite(t, s, func(q store.Q) error { return q.KVSet(ctx, "k1", "v2", 2) })
	if v, _, _ := s.Read().KVGet(ctx, "k1"); v != "v2" {
		t.Fatalf("KVSet upsert failed, got %q", v)
	}
	if _, ok, _ := s.Read().KVGet(ctx, "missing"); ok {
		t.Fatal("missing key should be ok=false")
	}
}

// testSharingExtensions covers the 0009 additions: recoverable publish
// passwords, the recipient-publish / anonymous-edit flags, note-user (type
// 100) share queries, and the anonymous-edit undo slot.
func testSharingExtensions(t *testing.T, s store.Store) {
	ctx := context.Background()
	owner := testUser(t, s)
	recipient := testUserEmail(t, s, "recipient-"+model.NewID()+"@t.local")
	other := testUserEmail(t, s, "other-"+model.NewID()+"@t.local")

	// Two different owners each hold a note with the SAME jop id (an
	// export/import collision) so cross-owner queries can be checked.
	jopID := model.NewID()
	ownerItem := model.NewID()
	otherItem := model.NewID()
	mustWrite(t, s, func(q store.Q) error {
		for _, it := range []*model.Item{
			{ID: ownerItem, UserID: owner.ID, Name: jopID + ".md", Content: []byte("x"), ContentSize: 1,
				JopID: jopID, JopType: model.JopNote, CreatedTime: 1, UpdatedTime: 1},
			{ID: otherItem, UserID: other.ID, Name: jopID + ".md", Content: []byte("y"), ContentSize: 1,
				JopID: jopID, JopType: model.JopNote, CreatedTime: 1, UpdatedTime: 1},
		} {
			if err := q.CreateItem(ctx, it); err != nil {
				return err
			}
			if _, err := q.CreateUserItem(ctx, it.UserID, it.ID, 1); err != nil {
				return err
			}
		}
		return nil
	})

	// New share columns round-trip through Create, Update and every scan.
	pub := &model.Share{ID: model.NewID(), OwnerID: owner.ID, ItemID: ownerItem,
		Type: model.ShareNote, NoteID: jopID, PasswordHash: "hash", PasswordPlain: "s3cret",
		AllowAnonymousEdit: true, CreatedTime: 1, UpdatedTime: 1}
	otherPub := &model.Share{ID: model.NewID(), OwnerID: other.ID, ItemID: otherItem,
		Type: model.ShareNote, NoteID: jopID, CreatedTime: 2, UpdatedTime: 2}
	mustWrite(t, s, func(q store.Q) error {
		if err := q.CreateShare(ctx, pub); err != nil {
			return err
		}
		return q.CreateShare(ctx, otherPub)
	})
	if got, _ := s.Read().ShareByID(ctx, pub.ID); got == nil ||
		got.PasswordPlain != "s3cret" || !got.AllowAnonymousEdit || got.AllowRecipientPublish {
		t.Fatalf("publish extension columns not persisted: %+v", got)
	}
	mustWrite(t, s, func(q store.Q) error {
		pub.PasswordPlain = ""
		pub.AllowAnonymousEdit = false
		pub.AllowRecipientPublish = true
		pub.Suspended = true
		pub.UpdatedTime = 3
		return q.UpdateShare(ctx, pub)
	})
	if got, _ := s.Read().ShareByID(ctx, pub.ID); got == nil ||
		got.PasswordPlain != "" || got.AllowAnonymousEdit || !got.AllowRecipientPublish || !got.Suspended {
		t.Fatalf("publish extension update not persisted: %+v", got)
	}

	// NoteSharesByJopID crosses owners and is ordered by created_time.
	all, err := s.Read().NoteSharesByJopID(ctx, jopID)
	if err != nil || len(all) != 2 || all[0].ID != pub.ID || all[1].ID != otherPub.ID {
		t.Fatalf("NoteSharesByJopID = %+v err=%v, want [pub, otherPub]", all, err)
	}

	// ItemByID returns content by primary key, no access scoping.
	if it, err := s.Read().ItemByID(ctx, ownerItem); err != nil || it == nil ||
		it.JopID != jopID || string(it.Content) != "x" {
		t.Fatalf("ItemByID = %+v err=%v", it, err)
	}
	if it, _ := s.Read().ItemByID(ctx, "nope"); it != nil {
		t.Fatal("ItemByID of a missing id should be nil")
	}

	// SharesByItemID returns every share pointing at an item, across owners.
	byItem, err := s.Read().SharesByItemID(ctx, ownerItem)
	if err != nil || len(byItem) != 1 || byItem[0].ID != pub.ID {
		t.Fatalf("SharesByItemID(ownerItem) = %+v err=%v, want [pub]", byItem, err)
	}

	// Note-user (type 100) share machinery.
	ns := &model.Share{ID: model.NewID(), OwnerID: owner.ID, ItemID: ownerItem,
		Type: model.ShareNoteUser, NoteID: jopID, CreatedTime: 4, UpdatedTime: 4}
	nsu := &model.ShareUser{ID: model.NewID(), ShareID: ns.ID, UserID: recipient.ID,
		Status: model.ShareAccepted, CanWrite: true, CreatedTime: 4, UpdatedTime: 4}
	mustWrite(t, s, func(q store.Q) error {
		if err := q.CreateShare(ctx, ns); err != nil {
			return err
		}
		return q.CreateShareUser(ctx, nsu)
	})

	gotShare, gotSU, err := s.Read().NoteShareForViewer(ctx, recipient.ID, jopID)
	if err != nil || gotShare == nil || gotShare.ID != ns.ID || gotSU == nil || !gotSU.CanWrite {
		t.Fatalf("NoteShareForViewer = %+v %+v err=%v", gotShare, gotSU, err)
	}
	if sh, su, _ := s.Read().NoteShareForViewer(ctx, other.ID, jopID); sh != nil || su != nil {
		t.Fatal("NoteShareForViewer must not match a non-member")
	}
	// A waiting membership confers nothing.
	mustWrite(t, s, func(q store.Q) error {
		nsu.Status = model.ShareWaiting
		return q.UpdateShareUser(ctx, nsu)
	})
	if sh, _, _ := s.Read().NoteShareForViewer(ctx, recipient.ID, jopID); sh != nil {
		t.Fatal("waiting membership must not grant access")
	}
	mustWrite(t, s, func(q store.Q) error {
		nsu.Status = model.ShareAccepted
		return q.UpdateShareUser(ctx, nsu)
	})

	grants, err := s.Read().NoteUserSharesForViewer(ctx, recipient.ID)
	if err != nil || len(grants) != 1 || grants[0].Share.ID != ns.ID || !grants[0].CanWrite {
		t.Fatalf("NoteUserSharesForViewer = %+v err=%v", grants, err)
	}
	if byOwner, _ := s.Read().NoteUserSharesByOwner(ctx, owner.ID); len(byOwner) != 1 || byOwner[0].ID != ns.ID {
		t.Fatalf("NoteUserSharesByOwner = %+v", byOwner)
	}
	if published, _ := s.Read().PublishedSharesByOwner(ctx, owner.ID); len(published) != 1 || published[0].ID != pub.ID {
		t.Fatalf("PublishedSharesByOwner = %+v", published)
	}
	if n, _ := s.Read().CountNoteSharesToViewer(ctx, recipient.ID); n != 1 {
		t.Fatalf("CountNoteSharesToViewer = %d, want 1", n)
	}
	if n, _ := s.Read().CountNoteSharesByOwner(ctx, owner.ID); n != 1 {
		t.Fatalf("CountNoteSharesByOwner = %d, want 1", n)
	}
	if n, _ := s.Read().CountPublishedSharesByOwner(ctx, owner.ID); n != 1 {
		t.Fatalf("CountPublishedSharesByOwner = %d, want 1", n)
	}

	// Deleting the note makes every joined list/count treat the grant as
	// dangling — it must confer and count nothing.
	mustWrite(t, s, func(q store.Q) error { return q.DeleteItemByID(ctx, ownerItem) })
	if grants, _ := s.Read().NoteUserSharesForViewer(ctx, recipient.ID); len(grants) != 0 {
		t.Fatalf("dangling grant should list nothing, got %+v", grants)
	}
	if n, _ := s.Read().CountNoteSharesToViewer(ctx, recipient.ID); n != 0 {
		t.Fatalf("dangling CountNoteSharesToViewer = %d, want 0", n)
	}
	if n, _ := s.Read().CountNoteSharesByOwner(ctx, owner.ID); n != 0 {
		t.Fatalf("dangling CountNoteSharesByOwner = %d, want 0", n)
	}
	if n, _ := s.Read().CountPublishedSharesByOwner(ctx, owner.ID); n != 0 {
		t.Fatalf("dangling CountPublishedSharesByOwner = %d, want 0", n)
	}

	// Undo slot: binary-safe body, upsert semantics, delete.
	body := []byte{0x00, 0xff, 0xfe, 'a', 0x00, 0x80}
	mustWrite(t, s, func(q store.Q) error {
		return q.ShareEditBackupUpsert(ctx, &model.ShareEditBackup{
			ShareID: pub.ID, Body: body, SourceUpdatedTime: 10, CreatedTime: 10})
	})
	b, err := s.Read().ShareEditBackupGet(ctx, pub.ID)
	if err != nil || b == nil || !bytes.Equal(b.Body, body) || b.SourceUpdatedTime != 10 {
		t.Fatalf("ShareEditBackupGet = %+v err=%v", b, err)
	}
	mustWrite(t, s, func(q store.Q) error {
		return q.ShareEditBackupUpsert(ctx, &model.ShareEditBackup{
			ShareID: pub.ID, Body: []byte("v2"), SourceUpdatedTime: 20, CreatedTime: 20})
	})
	if b, _ := s.Read().ShareEditBackupGet(ctx, pub.ID); b == nil || string(b.Body) != "v2" || b.SourceUpdatedTime != 20 {
		t.Fatalf("upsert should replace, got %+v", b)
	}
	if b, _ := s.Read().ShareEditBackupGet(ctx, "nope"); b != nil {
		t.Fatal("missing backup should be (nil, nil)")
	}
	mustWrite(t, s, func(q store.Q) error { return q.ShareEditBackupDelete(ctx, pub.ID) })
	if b, _ := s.Read().ShareEditBackupGet(ctx, pub.ID); b != nil {
		t.Fatal("deleted backup should be gone")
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
