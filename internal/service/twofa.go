package service

import (
	"context"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/store"
	"curtisanalytical.com/noplin/internal/twofa"
)

// recoveryCodeCost is the bcrypt cost for one-time recovery codes. They are
// high-entropy, single-use and short-lived, so a modest cost is sufficient.
const recoveryCodeCost = 10

// TwoFA is the service layer for TOTP enrollment, verification and admin
// controls. It combines the store with a twofa.Manager (which holds the
// server encryption key). Enrollment is per-user; the issuer labels accounts
// in authenticator apps.
type TwoFA struct {
	st     store.Store
	mgr    *twofa.Manager
	issuer string
	now    func() int64
}

// NewTwoFA builds the 2FA service.
func NewTwoFA(st store.Store, mgr *twofa.Manager, issuer string) *TwoFA {
	if issuer == "" {
		issuer = "Noplin"
	}
	return &TwoFA{st: st, mgr: mgr, issuer: issuer, now: func() int64 { return time.Now().UnixMilli() }}
}

// Setup generates a fresh secret for a user, persists it encrypted with
// enrollment still pending (totp_enabled stays false), clears any stale
// recovery codes, and returns the enrollment material to display.
func (t *TwoFA) Setup(ctx context.Context, user *model.User) (*twofa.Enrollment, error) {
	enc, enr, err := t.mgr.Generate(t.issuer, user.Email)
	if err != nil {
		return nil, err
	}
	err = t.st.WriteTx(ctx, func(q store.Q) error {
		u, err := q.UserByID(ctx, user.ID)
		if err != nil || u == nil {
			return err
		}
		u.TOTPSecret = enc
		u.TOTPEnabled = false
		u.UpdatedTime = t.now()
		if err := q.UpdateUser(ctx, u); err != nil {
			return err
		}
		return q.DeleteRecoveryCodesByUser(ctx, user.ID)
	})
	if err != nil {
		return nil, err
	}
	return enr, nil
}

// PendingEnrollment rebuilds the enrollment material (QR/URI) for a user whose
// secret is stored but not yet confirmed, so the setup page can re-render it.
func (t *TwoFA) PendingEnrollment(ctx context.Context, user *model.User) (*twofa.Enrollment, error) {
	if user.TOTPSecret == "" {
		return nil, nil
	}
	return t.mgr.EnrollmentFromEnc(t.issuer, user.Email, user.TOTPSecret)
}

// Enable confirms enrollment: it verifies code against the pending secret,
// marks 2FA enabled, and generates a fresh set of one-time recovery codes,
// returning the plaintext codes to show the user exactly once. It returns
// (nil, nil) when the code is wrong.
func (t *TwoFA) Enable(ctx context.Context, user *model.User, code string) ([]string, error) {
	if user.TOTPSecret == "" {
		return nil, nil
	}
	ok, err := t.mgr.Verify(user.TOTPSecret, strings.TrimSpace(code))
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, nil
	}
	plain, err := twofa.GenerateRecoveryCodes(twofa.DefaultRecoveryCodes)
	if err != nil {
		return nil, err
	}
	now := t.now()
	rows := make([]model.RecoveryCode, len(plain))
	for i, c := range plain {
		hash, err := bcrypt.GenerateFromPassword([]byte(c), recoveryCodeCost)
		if err != nil {
			return nil, err
		}
		rows[i] = model.RecoveryCode{
			ID: model.NewID(), UserID: user.ID, CodeHash: string(hash), CreatedTime: now,
		}
	}
	err = t.st.WriteTx(ctx, func(q store.Q) error {
		u, err := q.UserByID(ctx, user.ID)
		if err != nil || u == nil {
			return err
		}
		u.TOTPEnabled = true
		u.UpdatedTime = now
		if err := q.UpdateUser(ctx, u); err != nil {
			return err
		}
		if err := q.DeleteRecoveryCodesByUser(ctx, user.ID); err != nil {
			return err
		}
		return q.CreateRecoveryCodes(ctx, rows)
	})
	if err != nil {
		return nil, err
	}
	return plain, nil
}

// Disable turns off 2FA for a user and clears their secret and recovery codes.
func (t *TwoFA) Disable(ctx context.Context, userID string) error {
	return t.st.WriteTx(ctx, func(q store.Q) error {
		u, err := q.UserByID(ctx, userID)
		if err != nil || u == nil {
			return err
		}
		u.TOTPSecret = ""
		u.TOTPEnabled = false
		u.UpdatedTime = t.now()
		if err := q.UpdateUser(ctx, u); err != nil {
			return err
		}
		return q.DeleteRecoveryCodesByUser(ctx, userID)
	})
}

// AdminReset clears a user's 2FA entirely (lockout recovery). It also clears
// totp_required so the user is not immediately forced to re-enroll before an
// admin can help them.
func (t *TwoFA) AdminReset(ctx context.Context, userID string) error {
	return t.st.WriteTx(ctx, func(q store.Q) error {
		u, err := q.UserByID(ctx, userID)
		if err != nil || u == nil {
			return err
		}
		u.TOTPSecret = ""
		u.TOTPEnabled = false
		u.TOTPRequired = false
		u.UpdatedTime = t.now()
		if err := q.UpdateUser(ctx, u); err != nil {
			return err
		}
		return q.DeleteRecoveryCodesByUser(ctx, userID)
	})
}

// SetRequired toggles whether a user must enroll in 2FA.
func (t *TwoFA) SetRequired(ctx context.Context, userID string, required bool) error {
	return t.st.WriteTx(ctx, func(q store.Q) error {
		u, err := q.UserByID(ctx, userID)
		if err != nil || u == nil {
			return err
		}
		u.TOTPRequired = required
		u.UpdatedTime = t.now()
		return q.UpdateUser(ctx, u)
	})
}

// VerifyLogin checks a login second factor: first the current TOTP, then any
// unused recovery code (consuming it on match). code may be a 6-digit TOTP or
// an "xxxxx-xxxxx" recovery code.
func (t *TwoFA) VerifyLogin(ctx context.Context, user *model.User, code string) (bool, error) {
	code = strings.TrimSpace(code)
	if user.TOTPSecret == "" || !user.TOTPEnabled {
		return false, nil
	}
	if ok, err := t.mgr.Verify(user.TOTPSecret, code); err != nil {
		return false, err
	} else if ok {
		return true, nil
	}
	// Recovery codes: case-insensitive, dashes optional in what the user types.
	entered := normalizeRecovery(code)
	codes, err := t.st.Read().RecoveryCodesByUser(ctx, user.ID)
	if err != nil {
		return false, err
	}
	for _, rc := range codes {
		if rc.Used {
			continue
		}
		if bcrypt.CompareHashAndPassword([]byte(rc.CodeHash), []byte(entered)) == nil {
			if err := t.st.WriteTx(ctx, func(q store.Q) error {
				return q.MarkRecoveryCodeUsed(ctx, rc.ID)
			}); err != nil {
				return false, err
			}
			return true, nil
		}
	}
	return false, nil
}

// normalizeRecovery lowercases and reinserts the "xxxxx-xxxxx" dash so codes
// hash-match regardless of how the user typed them.
func normalizeRecovery(code string) string {
	s := strings.ToLower(strings.TrimSpace(code))
	s = strings.ReplaceAll(s, "-", "")
	if len(s) == 10 {
		return s[:5] + "-" + s[5:]
	}
	return strings.ToLower(strings.TrimSpace(code))
}
