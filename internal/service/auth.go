package service

import (
	"context"
	"time"

	"golang.org/x/crypto/bcrypt"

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
	h, err := bcrypt.GenerateFromPassword([]byte(model.NewID()), 12)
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
func (a *Auth) Login(ctx context.Context, email, password string, kind model.SessionKind) (*model.Session, *model.User, error) {
	user, err := a.st.Read().UserByEmail(ctx, email)
	if err != nil {
		return nil, nil, err
	}
	if user == nil || !user.Enabled {
		// Burn comparable time so account probing can't use timing.
		bcrypt.CompareHashAndPassword(timingDummyHash, []byte(password))
		return nil, nil, ErrBadCredentials
	}
	if bcrypt.CompareHashAndPassword([]byte(user.PasswordHash), []byte(password)) != nil {
		return nil, nil, ErrBadCredentials
	}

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
	err = a.st.WriteTx(ctx, func(q store.Q) error { return q.CreateSession(ctx, sess) })
	if err != nil {
		return nil, nil, err
	}
	return sess, user, nil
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
