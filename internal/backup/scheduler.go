package backup

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// Status reports the outcome of the most recently completed backup run.
type Status struct {
	LastRun  time.Time // zero if no run has completed yet
	LastPath string    // snapshot path from the most recent successful run
	LastErr  string    // error text from the most recent failed run, else ""
}

// Runner wraps a snapshot function with a mutex-guarded Status, so callers
// (e.g. a future web UI) can inspect the outcome of the last scheduled run.
type Runner struct {
	mu     sync.Mutex
	status Status
	run    func(context.Context) (string, error)
}

// NewRunner builds a Runner around a snapshot function that returns the
// resulting path, such as func(ctx) (string, error) { return backup.Run(ctx, conn, opts) }.
func NewRunner(run func(context.Context) (string, error)) *Runner {
	return &Runner{run: run}
}

// Do executes one backup and records its outcome. It matches the
// func(context.Context) error shape Schedule expects.
func (r *Runner) Do(ctx context.Context) error {
	path, err := r.run(ctx)

	r.mu.Lock()
	r.status = Status{LastRun: time.Now()}
	if err != nil {
		r.status.LastErr = err.Error()
	} else {
		r.status.LastPath = path
	}
	r.mu.Unlock()

	return err
}

// Status returns the outcome of the most recently completed run.
func (r *Runner) Status() Status {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.status
}

// Schedule runs fn every interval until ctx is canceled. The first run
// happens after one full interval elapses, not immediately at startup, so
// server boot never pays a snapshot's I/O cost. Errors are logged and do
// not stop the loop.
func Schedule(ctx context.Context, log *slog.Logger, interval time.Duration, fn func(context.Context) error) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := fn(ctx); err != nil {
				log.Error("backup failed", "error", err)
			} else {
				log.Info("backup complete")
			}
		}
	}
}
