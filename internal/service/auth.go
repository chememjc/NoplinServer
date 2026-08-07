package service

import (
	"context"
	"time"

	"curtisanalytical.com/noplin/internal/authcost"
	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/store"
)

// Auth manages credentials and sessions for both sync clients and the web UI.
type Auth struct {
	st  store.Store
	ttl time.Duration
	now func() int64
}

// timingDummyHash is a real bcrypt hash (of an unguessable random value)
// compared against when the account doesn't exist, so unknown-email and
// wrong-password failures take the same time.
var timingDummyHash = func() []byte {
	h, err := authcost.Generate([]byte(model.NewID()), 12)
	if err != nil {
		panic(err)
	}
	return h
}()

func NewAuth(st store.Store, ttl time.Duration) *Auth {
	return &Auth{st: st, ttl: ttl, now: func() int64 { return time.Now().UnixMilli() }}
}

// Login verifies credentials and creates a session. Disabled accounts and
// unknown emails fail identically to wrong passwords.
//
// Login deliberately does NOT enforce TOTP: it is the sync-API credential path
// (POST /api/sessions, X-API-AUTH), and sync clients cannot perform an
// interactive second-factor challenge. This matches stock Joplin. The web UI
// enforces 2FA itself by calling VerifyPassword + CreateSession around a TOTP
// challenge (see internal/web).
func (a *Auth) Login(ctx context.Context, email, password string, kind model.SessionKind) (*model.Session, *model.User, error) {
	user, err := a.VerifyPassword(ctx, email, password)
	if err != nil {
		return nil, nil, err
	}
	// A must-change (temporary) password is valid only for the web login,
	// which immediately forces the reset. Letting it mint sync-API sessions
	// would turn an emailed temporary credential into a long-lived one.
	// The web UI calls VerifyPassword directly and is unaffected.
	if user.MustChangePassword {
		return nil, nil, ErrPasswordChangeRequired
	}
	sess, err := a.CreateSession(ctx, user, kind)
	if err != nil {
		return nil, nil, err
	}
	return sess, user, nil
}

// VerifyPassword checks an email/password pair and returns the enabled user,
// or ErrBadCredentials. Unknown emails and disabled accounts fail identically
// to a wrong password (constant-time). It creates no session — the web login
// gate uses this to run a 2FA challenge before CreateSession.
func (a *Auth) VerifyPassword(ctx context.Context, email, password string) (*model.User, error) {
	user, err := a.st.Read().UserByEmail(ctx, email)
	if err != nil {
		return nil, err
	}
	if user == nil || !user.Enabled {
		// Burn comparable time so account probing can't use timing.
		_ = authcost.Compare(timingDummyHash, []byte(password))
		return nil, ErrBadCredentials
	}
	if authcost.Compare([]byte(user.PasswordHash), []byte(password)) != nil {
		return nil, ErrBadCredentials
	}
	return user, nil
}

// ListSessions returns the caller's non-expired sessions (any kind), newest first.
func (a *Auth) ListSessions(ctx context.Context, userID string) ([]model.Session, error) {
	cutoff := a.now() - a.ttl.Milliseconds()
	return a.st.Read().SessionsByUser(ctx, userID, cutoff)
}

// RevokeSession deletes one of the user's sessions. Returns true if a row was removed.
func (a *Auth) RevokeSession(ctx context.Context, userID, sessionID string) (bool, error) {
	if sessionID == "" {
		return false, nil
	}
	var deleted bool
	err := a.st.WriteTx(ctx, func(q store.Q) error {
		sess, err := q.SessionByID(ctx, sessionID)
		if err != nil {
			return err
		}
		if sess == nil || sess.UserID != userID {
			return nil
		}
		if err := q.DeleteSession(ctx, sessionID); err != nil {
			return err
		}
		deleted = true
		return nil
	})
	return deleted, err
}

// CreateSession issues a new session for an already-authenticated user.
func (a *Auth) CreateSession(ctx context.Context, user *model.User, kind model.SessionKind) (*model.Session, error) {
	now := a.now()
	sess := &model.Session{
		ID:          model.NewID(),
		UserID:      user.ID,
		Kind:        kind,
		CreatedTime: now,
		UpdatedTime: now,
	}
	if kind == model.SessionWeb {
		sess.CSRFToken = model.NewID()
	}
	if err := a.st.WriteTx(ctx, func(q store.Q) error { return q.CreateSession(ctx, sess) }); err != nil {
		return nil, err
	}
	return sess, nil
}

// SessionUser resolves a session id to its (enabled) user, or (nil, nil) if
// the session is unknown, expired, or the account is disabled.
func (a *Auth) SessionUser(ctx context.Context, sessionID string, kind model.SessionKind) (*model.User, *model.Session, error) {
	if sessionID == "" {
		return nil, nil, nil
	}
	q := a.st.Read()
	sess, err := q.SessionByID(ctx, sessionID)
	if err != nil {
		return nil, nil, err
	}
	if sess == nil || sess.Kind != kind || sess.CreatedTime < a.now()-a.ttl.Milliseconds() {
		return nil, nil, nil
	}
	user, err := q.UserByID(ctx, sess.UserID)
	if err != nil {
		return nil, nil, err
	}
	if user == nil || !user.Enabled {
		return nil, nil, nil
	}
	return user, sess, nil
}

// Logout deletes the session; unknown ids are a no-op.
func (a *Auth) Logout(ctx context.Context, sessionID string) error {
	return a.st.WriteTx(ctx, func(q store.Q) error { return q.DeleteSession(ctx, sessionID) })
}
