package service

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/store"
)

// Locks implements the sync lock protocol: short-TTL advisory locks that
// coordinate clients' sync sessions. Sync locks are shared; an exclusive
// lock (used for sync-target migrations and info.json updates) excludes
// everything from other clients.
type Locks struct {
	st  store.Store
	ttl time.Duration
	now func() int64
}

func NewLocks(st store.Store, ttl time.Duration) *Locks {
	return &Locks{st: st, ttl: ttl, now: func() int64 { return time.Now().UnixMilli() }}
}

func (l *Locks) validate(t model.LockType, ct model.ClientType, clientID string) error {
	if t != model.LockSync && t != model.LockExclusive {
		return fmt.Errorf("%w: invalid lock type", ErrInvalidLock)
	}
	if ct != model.ClientDesktop && ct != model.ClientMobile && ct != model.ClientCLI {
		return fmt.Errorf("%w: invalid client type", ErrInvalidLock)
	}
	if clientID == "" || len(clientID) > 64 {
		return fmt.Errorf("%w: invalid client id", ErrInvalidLock)
	}
	return nil
}

func sameClient(a model.Lock, ct model.ClientType, clientID string) bool {
	return a.ClientType == ct && a.ClientID == clientID
}

// Acquire takes or refreshes a lock. Conflicts return ErrHasExclusiveLock
// or ErrHasSyncLock, which the API maps to the 409 codes clients match on.
func (l *Locks) Acquire(ctx context.Context, userID string, t model.LockType, ct model.ClientType, clientID string) (*model.Lock, error) {
	if err := l.validate(t, ct, clientID); err != nil {
		return nil, err
	}
	now := l.now()
	cutoff := now - l.ttl.Milliseconds()
	var out *model.Lock

	err := l.st.WriteTx(ctx, func(q store.Q) error {
		if err := q.DeleteLocksBefore(ctx, userID, cutoff); err != nil {
			return err
		}
		active, err := q.Locks(ctx, userID, cutoff)
		if err != nil {
			return err
		}
		for _, a := range active {
			if sameClient(a, ct, clientID) {
				continue // own locks never conflict; the upsert refreshes them
			}
			if a.Type == model.LockExclusive {
				return ErrHasExclusiveLock
			}
			if t == model.LockExclusive && a.Type == model.LockSync {
				return ErrHasSyncLock
			}
		}

		lock := &model.Lock{
			ID: model.NewID(), UserID: userID, Type: t,
			ClientType: ct, ClientID: clientID, UpdatedTime: now,
		}
		// The upsert keeps the original lock id when refreshing.
		if err := q.UpsertLock(ctx, lock); err != nil {
			return err
		}
		rows, err := q.Locks(ctx, userID, cutoff)
		if err != nil {
			return err
		}
		for _, a := range rows {
			if a.Type == t && sameClient(a, ct, clientID) {
				out = &a
				return nil
			}
		}
		return fmt.Errorf("lock not found after upsert")
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Release deletes the lock named "<type>_<clientType>_<clientId>". Missing
// locks release successfully (idempotent).
func (l *Locks) Release(ctx context.Context, userID, name string) error {
	parts := strings.SplitN(name, "_", 3)
	if len(parts) != 3 {
		return fmt.Errorf("%w: bad lock name %q", ErrInvalidLock, name)
	}
	t, err1 := strconv.Atoi(parts[0])
	ct, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil {
		return fmt.Errorf("%w: bad lock name %q", ErrInvalidLock, name)
	}
	return l.st.WriteTx(ctx, func(q store.Q) error {
		return q.DeleteLock(ctx, userID, model.LockType(t), model.ClientType(ct), parts[2])
	})
}

// List returns the user's active (non-expired) locks.
func (l *Locks) List(ctx context.Context, userID string) ([]model.Lock, error) {
	cutoff := l.now() - l.ttl.Milliseconds()
	locks, err := l.st.Read().Locks(ctx, userID, cutoff)
	if err != nil {
		return nil, err
	}
	if locks == nil {
		locks = []model.Lock{}
	}
	return locks, nil
}
