package service

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"curtisanalytical.com/noplin/internal/store"
)

// Retention prunes superseded change-log rows and expired sessions so the
// database doesn't grow without bound.
type Retention struct {
	st         store.Store
	changeTTL  time.Duration
	sessionTTL time.Duration
	log        *slog.Logger
	now        func() int64
}

// NewRetention builds a Retention job. changeTTL bounds how long superseded
// (non-latest) update rows are kept in the change log; sessionTTL bounds how
// long expired sessions linger before deletion.
func NewRetention(st store.Store, changeTTL, sessionTTL time.Duration, log *slog.Logger) *Retention {
	return &Retention{
		st: st, changeTTL: changeTTL, sessionTTL: sessionTTL, log: log,
		now: func() int64 { return time.Now().UnixMilli() },
	}
}

// RunOnce prunes superseded changes older than changeTTL and sessions older
// than sessionTTL in a single write transaction, then logs the counts.
func (r *Retention) RunOnce(ctx context.Context) error {
	now := r.now()
	changeCutoff := now - r.changeTTL.Milliseconds()
	sessionCutoff := now - r.sessionTTL.Milliseconds()

	var prunedChanges, prunedSessions int64
	err := r.st.WriteTx(ctx, func(q store.Q) error {
		var err error
		prunedChanges, err = q.PruneSupersededChanges(ctx, changeCutoff)
		if err != nil {
			return fmt.Errorf("prune superseded changes: %w", err)
		}
		prunedSessions, err = q.DeleteSessionsBefore(ctx, sessionCutoff)
		if err != nil {
			return fmt.Errorf("prune expired sessions: %w", err)
		}
		return nil
	})
	if err != nil {
		return err
	}
	r.log.Info("retention pass complete",
		"pruned_changes", prunedChanges, "pruned_sessions", prunedSessions)
	return nil
}

// Schedule runs RunOnce every interval (defaulting to 1h if interval <= 0)
// until ctx is canceled. Errors are logged and do not stop the loop.
func (r *Retention) Schedule(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = time.Hour
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := r.RunOnce(ctx); err != nil {
				r.log.Error("retention pass failed", "error", err)
			}
		}
	}
}
