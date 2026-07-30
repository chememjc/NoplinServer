package backup

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"
)

// A fixed zone keeps NextRun expectations independent of the host TZ and of
// DST transitions.
var tz = time.FixedZone("TST", -5*3600)

func at(y int, mo time.Month, d, h, mi int) time.Time {
	return time.Date(y, mo, d, h, mi, 0, 0, tz)
}

func TestNextRunHourGrid(t *testing.T) {
	s := Schedule{Enabled: true, Interval: 6 * time.Hour, AnchorHour: 3}
	cases := []struct {
		now, want time.Time
	}{
		{at(2026, 7, 29, 4, 0), at(2026, 7, 29, 9, 0)},
		{at(2026, 7, 29, 9, 0), at(2026, 7, 29, 15, 0)},  // exactly on a grid point → strictly after
		{at(2026, 7, 29, 22, 30), at(2026, 7, 30, 3, 0)}, // crosses midnight
		{at(2026, 7, 29, 2, 59), at(2026, 7, 29, 3, 0)},
	}
	for _, c := range cases {
		if got := NextRun(c.now, s); !got.Equal(c.want) {
			t.Errorf("NextRun(%v) = %v, want %v", c.now, got, c.want)
		}
	}
}

func TestNextRunDayGridKeepsAnchorPhase(t *testing.T) {
	s := Schedule{Enabled: true, Interval: 3 * 24 * time.Hour, AnchorHour: 2, AnchorMin: 30}
	first := NextRun(at(2026, 7, 29, 12, 0), s)
	if first.Hour() != 2 || first.Minute() != 30 {
		t.Fatalf("day-grid run not at anchor time: %v", first)
	}
	// The following grid point is exactly one interval later, and asking from
	// just after the first run must land on it (restart invariance).
	second := NextRun(first.Add(time.Minute), s)
	if want := first.Add(s.Interval); !second.Equal(want) {
		t.Errorf("second run %v, want %v", second, want)
	}
}

func TestNextRunBeforeReferenceEpoch(t *testing.T) {
	// Times before the fixed 2020 reference date must still produce the next
	// grid point after now, not a point in the far future or past.
	s := Schedule{Enabled: true, Interval: 6 * time.Hour, AnchorHour: 3}
	now := at(2019, 5, 1, 4, 0)
	got := NextRun(now, s)
	if !got.After(now) || got.Sub(now) > s.Interval {
		t.Errorf("pre-epoch NextRun(%v) = %v; want within one interval after now", now, got)
	}
	if got.Hour()%6 != 3 {
		t.Errorf("pre-epoch run off anchor grid: %v", got)
	}
}

func TestNextRunDisabled(t *testing.T) {
	if got := NextRun(at(2026, 7, 29, 4, 0), Schedule{Enabled: false, Interval: time.Hour}); !got.IsZero() {
		t.Errorf("disabled schedule returned %v, want zero", got)
	}
	if got := NextRun(at(2026, 7, 29, 4, 0), Schedule{Enabled: true}); !got.IsZero() {
		t.Errorf("zero-interval schedule returned %v, want zero", got)
	}
}

// The regression that matters most: ScheduleLoop must actually fire fn at
// grid points. (An earlier version recomputed NextRun after waking — always
// strictly future — and never ran anything.)
func TestScheduleLoopFires(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	fn := func(context.Context) error {
		mu.Lock()
		calls++
		mu.Unlock()
		return nil
	}
	s := Schedule{Enabled: true, Interval: 150 * time.Millisecond}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ScheduleLoop(ctx, log, func() Schedule { return s }, fn)

	mu.Lock()
	n := calls
	mu.Unlock()
	if n < 4 || n > 9 {
		t.Fatalf("fn ran %d times over 1s with a 150ms interval; want ~6", n)
	}
}

// An instantly-failing fn must run once per grid point, not storm.
func TestScheduleLoopNoErrorStorm(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	fn := func(context.Context) error {
		mu.Lock()
		calls++
		mu.Unlock()
		return errors.New("disk full")
	}
	s := Schedule{Enabled: true, Interval: 200 * time.Millisecond}
	ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
	defer cancel()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ScheduleLoop(ctx, log, func() Schedule { return s }, fn)

	mu.Lock()
	n := calls
	mu.Unlock()
	if n < 2 || n > 5 {
		t.Fatalf("erroring fn ran %d times over 700ms with a 200ms interval; want ~3", n)
	}
}

func TestScheduleLoopDisabledNeverRuns(t *testing.T) {
	calls := 0
	fn := func(context.Context) error { calls++; return nil }
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ScheduleLoop(ctx, log, func() Schedule { return Schedule{Enabled: false, Interval: time.Hour} }, fn)
	if calls != 0 {
		t.Fatalf("disabled schedule ran fn %d times", calls)
	}
}

func TestScheduleFromValues(t *testing.T) {
	fallback := 24 * time.Hour
	cases := []struct {
		name    string
		value   int64
		unit    string
		anchor  string
		wantErr bool
		want    time.Duration
	}{
		{"unset uses fallback", 0, "", "", false, fallback},
		{"hours ok", 6, "hours", "03:00", false, 6 * time.Hour},
		{"hours max", 744, "hours", "", false, 744 * time.Hour},
		{"days ok", 31, "days", "", false, 744 * time.Hour},
		{"hours zero", 0, "hours", "", true, 0},
		{"hours over", 745, "hours", "", true, 0},
		{"days over", 32, "days", "", true, 0},
		{"days negative", -1, "days", "", true, 0},
		{"bad unit", 6, "weeks", "", true, 0},
		{"value without unit", 6, "", "", true, 0},
		{"bad anchor", 6, "hours", "25:99", true, 0},
		{"bad anchor format", 6, "hours", "3pm", true, 0},
	}
	for _, c := range cases {
		s, err := ScheduleFromValues(true, c.value, c.unit, c.anchor, fallback)
		if c.wantErr {
			if err == nil {
				t.Errorf("%s: want error, got %+v", c.name, s)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: unexpected error %v", c.name, err)
			continue
		}
		if s.Interval != c.want {
			t.Errorf("%s: interval %v, want %v", c.name, s.Interval, c.want)
		}
	}

	// Anchor parsing and default.
	s, err := ScheduleFromValues(true, 2, "days", "23:45", fallback)
	if err != nil || s.AnchorHour != 23 || s.AnchorMin != 45 {
		t.Errorf("anchor parse: %+v err=%v", s, err)
	}
	s, err = ScheduleFromValues(true, 0, "", "", fallback)
	if err != nil || s.AnchorHour != 2 || s.AnchorMin != 0 {
		t.Errorf("anchor default: %+v err=%v", s, err)
	}
	if _, err := ScheduleFromValues(true, 0, "", "", 0); err == nil {
		t.Error("non-positive fallback: want error")
	}
}
