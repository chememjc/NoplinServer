package ratelimit

import (
	"strconv"
	"testing"
	"time"
)

func newTestLimiter(max int, window time.Duration) (*Limiter, *time.Time) {
	now := time.Unix(1_700_000_000, 0)
	l := New(max, window)
	l.now = func() time.Time { return now }
	return l, &now
}

func TestAllowCountsPerKeyAndExpires(t *testing.T) {
	l, now := newTestLimiter(3, time.Minute)

	for i := range 3 {
		if !l.Allow("ip:a") {
			t.Fatalf("attempt %d should be allowed", i)
		}
	}
	if l.Allow("ip:a") {
		t.Fatal("4th attempt should be refused")
	}
	// A different key has its own budget.
	if !l.Allow("ip:b") {
		t.Fatal("a separate key must not share the exhausted budget")
	}
	// The window rolls over.
	*now = now.Add(time.Minute + time.Second)
	if !l.Allow("ip:a") {
		t.Fatal("bucket should reset after the window")
	}
}

func TestAllowRefusesIfAnyKeyExhaustedAndRecordsNothing(t *testing.T) {
	l, _ := newTestLimiter(2, time.Minute)

	// Exhaust the account dimension only.
	l.Record("user:a@b.c")
	l.Record("user:a@b.c")

	if l.Allow("ip:fresh", "user:a@b.c") {
		t.Fatal("an exhausted account key must refuse the request")
	}
	// The fresh IP key must not have been charged for the refused attempt,
	// otherwise one saturated dimension drains the others.
	if !l.Allowed("ip:fresh") {
		t.Fatal("refused call must not consume the other keys' budget")
	}
	if !l.Allow("ip:fresh") || !l.Allow("ip:fresh") {
		t.Fatal("ip:fresh should still have its full budget")
	}
	if l.Allow("ip:fresh") {
		t.Fatal("ip:fresh should now be exhausted")
	}
}

func TestAllowedDoesNotRecord(t *testing.T) {
	l, _ := newTestLimiter(1, time.Minute)
	for range 5 {
		if !l.Allowed("k") {
			t.Fatal("Allowed must not consume budget")
		}
	}
	if !l.Allow("k") {
		t.Fatal("budget should still be intact")
	}
	if l.Allowed("k") {
		t.Fatal("budget should now be spent")
	}
}

func TestResetClearsBucket(t *testing.T) {
	l, _ := newTestLimiter(1, time.Minute)
	l.Record("user:a")
	if l.Allowed("user:a") {
		t.Fatal("precondition: bucket exhausted")
	}
	// A successful login clears the account bucket so a third party cannot
	// lock a user out of their own account by burning failures.
	l.Reset("user:a")
	if !l.Allowed("user:a") {
		t.Fatal("Reset should clear the bucket")
	}
}

func TestKeyFloodIsMemoryBounded(t *testing.T) {
	l, _ := newTestLimiter(5, time.Hour)
	l.maxKeys = 100

	// An attacker rotating source addresses within one window must not be able
	// to grow the map without limit.
	for i := range 10_000 {
		l.Allow("ip:" + strconv.Itoa(i))
	}
	if got := len(l.buckets); got > l.maxKeys {
		t.Fatalf("tracked buckets = %d, want <= %d", got, l.maxKeys)
	}
}

// TestFailClosedWhenMapFullOfAtLimitBuckets: once every tracked bucket is at
// the limit and the map is full, new keys must be refused rather than admitted
// untracked (the prior fail-open hole).
func TestFailClosedWhenMapFullOfAtLimitBuckets(t *testing.T) {
	l, _ := newTestLimiter(1, time.Hour)
	l.maxKeys = 8
	for i := range 8 {
		if !l.Allow("ip:" + strconv.Itoa(i)) {
			t.Fatalf("seed %d should be allowed", i)
		}
		// Exhaust each to at-limit so makeRoom will not evict them.
		if l.Allow("ip:" + strconv.Itoa(i)) {
			t.Fatalf("seed %d second hit should exhaust", i)
		}
	}
	if l.Allow("ip:fresh-attacker") {
		t.Fatal("new key must be refused when map is full of at-limit buckets")
	}
	if got := len(l.buckets); got > l.maxKeys {
		t.Fatalf("buckets = %d, want <= %d", got, l.maxKeys)
	}
}

func TestExpiredBucketsAreSweptWithinWindow(t *testing.T) {
	l, now := newTestLimiter(5, time.Minute)
	for i := range 200 {
		l.Allow("ip:" + strconv.Itoa(i))
	}
	if len(l.buckets) == 0 {
		t.Fatal("precondition: buckets recorded")
	}
	// Once everything has expired, ordinary traffic should drain the map
	// rather than waiting for a periodic full sweep.
	*now = now.Add(2 * time.Minute)
	for range 500 {
		l.Allow("ip:steady")
	}
	if got := len(l.buckets); got > 10 {
		t.Fatalf("expired buckets not swept: %d remain", got)
	}
}
