package api

import (
	"testing"
	"time"
)

func TestLimiterAllows(t *testing.T) {
	l := newLoginLimiter(3, time.Minute)
	for i := 0; i < 3; i++ {
		if !l.allow("1.1.1.1") {
			t.Fatalf("attempt %d should be allowed", i)
		}
	}
	if l.allow("1.1.1.1") {
		t.Fatal("4th attempt should be blocked")
	}
	// A different IP is independent.
	if !l.allow("2.2.2.2") {
		t.Fatal("other IP should be allowed")
	}
}

// TestLimiterEviction verifies stale/empty buckets are swept, bounding memory.
func TestLimiterEviction(t *testing.T) {
	l := newLoginLimiter(3, 20*time.Millisecond)
	l.allow("1.1.1.1")
	if len(l.attempts) != 1 {
		t.Fatalf("expected 1 bucket, got %d", len(l.attempts))
	}
	// Let the window (and thus the bucket's attempts) go stale, then trigger a
	// sweep via a request from a different IP.
	time.Sleep(35 * time.Millisecond)
	l.allow("2.2.2.2")
	if _, ok := l.attempts["1.1.1.1"]; ok {
		t.Fatal("stale bucket should have been evicted")
	}
	if len(l.attempts) != 1 {
		t.Fatalf("expected only the fresh bucket, got %d", len(l.attempts))
	}
}
