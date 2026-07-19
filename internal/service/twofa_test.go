package service

import (
	"context"
	"testing"
	"time"

	"github.com/pquerna/otp/totp"

	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/store"
	"curtisanalytical.com/noplin/internal/twofa"
)

func newTestTwoFA(t *testing.T, st store.Store) *TwoFA {
	t.Helper()
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 7)
	}
	mgr, err := twofa.NewManager(key)
	if err != nil {
		t.Fatal(err)
	}
	return NewTwoFA(st, mgr, "NoplinTest")
}

func makeUser(t *testing.T, st store.Store, email string) *model.User {
	t.Helper()
	u := &model.User{ID: model.NewID(), Email: email, PasswordHash: "x",
		Enabled: true, CreatedTime: 1, UpdatedTime: 1}
	mustWrite(t, st, func(q store.Q) error { return q.CreateUser(context.Background(), u) })
	return u
}

// currentCode derives the current TOTP for a user's stored (encrypted) secret
// by decrypting via a fresh manager sharing the service's key path is not
// possible from outside; instead we read the enrollment secret returned by
// Setup. Callers pass the plaintext secret.
func currentCode(t *testing.T, secret string) string {
	t.Helper()
	code, err := totp.GenerateCode(secret, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return code
}

func TestTwoFAEnrollEnableVerify(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	tf := newTestTwoFA(t, st)
	u := makeUser(t, st, "a@test.local")

	enr, err := tf.Setup(ctx, u)
	if err != nil {
		t.Fatal(err)
	}
	// After Setup the user has a pending (disabled) secret.
	u, _ = st.Read().UserByID(ctx, u.ID)
	if u.TOTPSecret == "" || u.TOTPEnabled {
		t.Fatalf("after setup expected pending secret, disabled: %+v", u)
	}

	// A wrong code does not enable.
	codes, err := tf.Enable(ctx, u, "000000")
	if err != nil {
		t.Fatal(err)
	}
	if codes != nil {
		t.Fatal("wrong code must not enable 2FA")
	}

	// The correct current code enables and returns recovery codes.
	codes, err = tf.Enable(ctx, u, currentCode(t, enr.Secret))
	if err != nil {
		t.Fatal(err)
	}
	if len(codes) != twofa.DefaultRecoveryCodes {
		t.Fatalf("got %d recovery codes, want %d", len(codes), twofa.DefaultRecoveryCodes)
	}
	u, _ = st.Read().UserByID(ctx, u.ID)
	if !u.TOTPEnabled {
		t.Fatal("user should be TOTP-enabled after Enable")
	}

	// VerifyLogin accepts the current TOTP.
	if ok, err := tf.VerifyLogin(ctx, u, currentCode(t, enr.Secret)); err != nil || !ok {
		t.Fatalf("current TOTP should verify at login (ok=%v err=%v)", ok, err)
	}
	// And rejects a bad code.
	if ok, _ := tf.VerifyLogin(ctx, u, "111111"); ok {
		t.Fatal("bad code must not verify at login")
	}
}

func TestTwoFARecoveryCodeSingleUse(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	tf := newTestTwoFA(t, st)
	u := makeUser(t, st, "b@test.local")

	enr, err := tf.Setup(ctx, u)
	if err != nil {
		t.Fatal(err)
	}
	u, _ = st.Read().UserByID(ctx, u.ID)
	codes, err := tf.Enable(ctx, u, currentCode(t, enr.Secret))
	if err != nil {
		t.Fatal(err)
	}
	u, _ = st.Read().UserByID(ctx, u.ID)

	rc := codes[0]
	// First use succeeds.
	if ok, err := tf.VerifyLogin(ctx, u, rc); err != nil || !ok {
		t.Fatalf("recovery code first use should succeed (ok=%v err=%v)", ok, err)
	}
	// Second use fails (consumed).
	if ok, _ := tf.VerifyLogin(ctx, u, rc); ok {
		t.Fatal("recovery code must be single-use")
	}
	// A different, unused code still works.
	if ok, err := tf.VerifyLogin(ctx, u, codes[1]); err != nil || !ok {
		t.Fatalf("second recovery code should still work (ok=%v err=%v)", ok, err)
	}
}

func TestTwoFAAdminResetAndRequire(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	tf := newTestTwoFA(t, st)
	u := makeUser(t, st, "c@test.local")

	enr, _ := tf.Setup(ctx, u)
	u, _ = st.Read().UserByID(ctx, u.ID)
	if _, err := tf.Enable(ctx, u, currentCode(t, enr.Secret)); err != nil {
		t.Fatal(err)
	}

	// Admin reset clears everything.
	if err := tf.AdminReset(ctx, u.ID); err != nil {
		t.Fatal(err)
	}
	u, _ = st.Read().UserByID(ctx, u.ID)
	if u.TOTPEnabled || u.TOTPSecret != "" || u.TOTPRequired {
		t.Fatalf("admin reset should clear 2FA fully: %+v", u)
	}
	if rcs, _ := st.Read().RecoveryCodesByUser(ctx, u.ID); len(rcs) != 0 {
		t.Fatalf("admin reset should delete recovery codes, got %d", len(rcs))
	}

	// SetRequired toggles the flag.
	if err := tf.SetRequired(ctx, u.ID, true); err != nil {
		t.Fatal(err)
	}
	u, _ = st.Read().UserByID(ctx, u.ID)
	if !u.TOTPRequired {
		t.Fatal("SetRequired(true) should set totp_required")
	}
}
