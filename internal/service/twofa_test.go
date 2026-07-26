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

// enrolledUser creates a user with 2FA fully enabled, returning the service,
// the reloaded user and the plaintext TOTP secret.
func enrolledUser(t *testing.T, st store.Store, email string) (*TwoFA, *model.User, string) {
	t.Helper()
	ctx := context.Background()
	tf := newTestTwoFA(t, st)
	u := makeUser(t, st, email)
	enr, err := tf.Setup(ctx, u)
	if err != nil {
		t.Fatal(err)
	}
	// Setup persists the pending secret but does not mutate the caller's
	// struct; Enable reads user.TOTPSecret, so reload before enabling.
	u, err = st.Read().UserByID(ctx, u.ID)
	if err != nil || u == nil {
		t.Fatalf("reload after setup: %v", err)
	}
	codes, err := tf.Enable(ctx, u, currentCode(t, enr.Secret))
	if err != nil {
		t.Fatal(err)
	}
	if codes == nil {
		t.Fatal("enrollment did not enable 2FA")
	}
	u, err = st.Read().UserByID(ctx, u.ID)
	if err != nil || u == nil {
		t.Fatalf("reload after enable: %v", err)
	}
	return tf, u, enr.Secret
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

// TestTOTPCodeCannotBeReplayed pins RFC 6238 §5.2 one-time use. Validation
// allows a ±1 step skew, so without a consumed-step record an observed code
// stays usable for ~90 seconds.
func TestTOTPCodeCannotBeReplayed(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	svc, user, secret := enrolledUser(t, st, "replay@test.local")

	code := currentCode(t, secret)
	ok, err := svc.VerifyLogin(ctx, user, code)
	if err != nil || !ok {
		t.Fatalf("first use of a valid code: ok=%v err=%v", ok, err)
	}
	// Same code, still inside its validity window.
	ok, err = svc.VerifyLogin(ctx, user, code)
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Fatal("a TOTP code was accepted twice: replay is possible")
	}
}

// TestWrongTOTPSkipsRecoveryCodeHashing pins the bcrypt short-circuit: a
// 6-digit code that is not a recovery code must not trigger 10 bcrypt
// comparisons, which would be a cheap CPU-amplification primitive.
func TestWrongTOTPSkipsRecoveryCodeHashing(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	svc, user, _ := enrolledUser(t, st, "amplify@test.local")

	start := time.Now()
	for range 20 {
		if ok, _ := svc.VerifyLogin(ctx, user, "000000"); ok {
			t.Fatal("000000 should not verify")
		}
	}
	// 20 attempts x 10 recovery codes at bcrypt cost 10 would be ~12s. The
	// shape check makes each attempt effectively free; the bound is loose
	// enough to be robust on slow CI but far below the unguarded cost.
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("20 wrong-TOTP attempts took %v: recovery-code hashing is not being skipped", elapsed)
	}

	// A correctly-shaped but wrong recovery code still gets checked properly.
	if ok, err := svc.VerifyLogin(ctx, user, "abcde-12345"); err != nil || ok {
		t.Fatalf("bogus recovery code: ok=%v err=%v", ok, err)
	}
}
