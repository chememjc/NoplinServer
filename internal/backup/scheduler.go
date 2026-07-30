package backup

import (
	"context"
	"fmt"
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
// (e.g. the web UI) can inspect the outcome of the last scheduled run.
type Runner struct {
	runMu  sync.Mutex // serializes the snapshot itself
	mu     sync.Mutex // guards status
	status Status
	run    func(context.Context) (string, error)
}

// NewRunner builds a Runner around a snapshot function that returns the
// resulting path, such as func(ctx) (string, error) { return backup.Run(ctx, conn, opts) }.
func NewRunner(run func(context.Context) (string, error)) *Runner {
	return &Runner{run: run}
}

// Do executes one backup and records its outcome. It matches the
// func(context.Context) error shape ScheduleLoop expects. Runs are
// serialized: a manual "backup now" landing on top of a scheduled run (or a
// double-click) queues instead of racing the same same-second snapshot name.
func (r *Runner) Do(ctx context.Context) error {
	r.runMu.Lock()
	path, err := r.run(ctx)
	r.runMu.Unlock()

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

// Interval bounds for admin-set schedules: 1 hour to one month (31 days).
// A config-file fallback interval outside this range is still honored, so
// pre-existing deployments with unusual intervals keep working.
const (
	MinInterval = time.Hour
	MaxInterval = 744 * time.Hour
)

// Schedule is a resolved backup schedule: whether scheduled runs happen at
// all, how far apart they are, and the anchor time-of-day that phases the
// run grid into low-use hours.
type Schedule struct {
	Enabled    bool
	Interval   time.Duration
	AnchorHour int
	AnchorMin  int
}

// ScheduleFromValues builds a Schedule from raw admin-settings values.
// value/unit express the interval ("hours" 1..744 or "days" 1..31); when
// value is zero (never set) the config-file fallbackInterval applies.
// anchor is "HH:MM" server-local, defaulting to 02:00 when empty. Invalid
// stored values return an error; callers should fall back to the config
// schedule rather than silently guessing.
func ScheduleFromValues(enabled bool, value int64, unit, anchor string, fallbackInterval time.Duration) (Schedule, error) {
	s := Schedule{Enabled: enabled, AnchorHour: 2}

	switch {
	case value == 0 && unit == "":
		if fallbackInterval <= 0 {
			return Schedule{}, fmt.Errorf("backup: fallback interval must be positive, got %v", fallbackInterval)
		}
		s.Interval = fallbackInterval
	case unit == "hours":
		if value < 1 || value > 744 {
			return Schedule{}, fmt.Errorf("backup: interval must be 1..744 hours, got %d", value)
		}
		s.Interval = time.Duration(value) * time.Hour
	case unit == "days":
		if value < 1 || value > 31 {
			return Schedule{}, fmt.Errorf("backup: interval must be 1..31 days, got %d", value)
		}
		s.Interval = time.Duration(value) * 24 * time.Hour
	default:
		return Schedule{}, fmt.Errorf("backup: unknown interval unit %q", unit)
	}

	if anchor != "" {
		t, err := time.Parse("15:04", anchor)
		if err != nil {
			return Schedule{}, fmt.Errorf("backup: bad anchor time %q: %w", anchor, err)
		}
		s.AnchorHour, s.AnchorMin = t.Hour(), t.Minute()
	}
	return s, nil
}

// NextRun returns the earliest scheduled run strictly after now, or the zero
// time when the schedule is disabled. Runs sit on a fixed grid — a constant
// reference date at the anchor time (in now's location) plus whole multiples
// of the interval — so the schedule is deterministic across restarts: 6h
// anchored at 03:00 always fires at 03/09/15/21:00. Grid arithmetic is in
// absolute time, so across a DST shift the wall-clock firing time moves by
// the offset change (documented, not corrected).
func NextRun(now time.Time, s Schedule) time.Time {
	if !s.Enabled || s.Interval <= 0 {
		return time.Time{}
	}
	ref := time.Date(2020, 1, 1, s.AnchorHour, s.AnchorMin, 0, 0, now.Location())
	k := now.Sub(ref) / s.Interval
	next := ref.Add(k * s.Interval)
	// Truncation toward zero (and Duration saturation for far-away times) can
	// leave next behind now; jump forward by the whole remaining multiple in
	// one step rather than walking interval-by-interval, then correct any
	// single-step overshoot.
	for !next.After(now) {
		steps := now.Sub(next)/s.Interval + 1
		next = next.Add(steps * s.Interval)
	}
	for prev := next.Add(-s.Interval); prev.After(now); prev = next.Add(-s.Interval) {
		next = prev
	}
	return next
}

// recheckInterval bounds how long ScheduleLoop sleeps before re-reading its
// provider, so an admin's schedule change takes effect within seconds
// without restarting the server.
const recheckInterval = 30 * time.Second

// ScheduleLoop runs fn at each grid point of the schedule returned by
// provider, until ctx is canceled. The pending grid point is remembered
// across sleeps — recomputing it after waking would always yield a
// strictly-future time and the run would be skipped forever. The provider is
// re-consulted at least every recheckInterval, and any schedule change
// recomputes the target; a disabled schedule idles rather than exiting.
// After a run (success or failure) the next target is derived from the
// current time, and NextRun's strictly-after contract makes it future — so
// a long or instantly-failing fn can neither double-fire a grid point nor
// storm. Errors from fn are logged and do not stop the loop.
func ScheduleLoop(ctx context.Context, log *slog.Logger, provider func() Schedule, fn func(context.Context) error) {
	timer := time.NewTimer(recheckInterval)
	defer timer.Stop()
	var (
		prev   Schedule
		target time.Time // pending grid point; zero when disabled
	)
	for {
		s := provider()
		if s != prev {
			prev = s
			if s.Enabled && s.Interval > 0 {
				target = NextRun(time.Now(), s)
			} else {
				target = time.Time{}
			}
		}
		if !target.IsZero() && !time.Now().Before(target) {
			if err := fn(ctx); err != nil {
				log.Error("backup failed", "error", err)
			} else {
				log.Info("backup complete")
			}
			target = NextRun(time.Now(), s)
		}
		wait := recheckInterval
		if !target.IsZero() {
			if until := time.Until(target); until < wait {
				wait = until
			}
		}
		if wait <= 0 {
			// The target arrived while this iteration ran; loop again now.
			continue
		}
		timer.Reset(wait)
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
	}
}
