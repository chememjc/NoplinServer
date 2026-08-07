// Package ratelimit provides the fixed-window limiter shared by the web UI
// and sync API login paths, the password-reset form and the public share
// unlock form.
//
// It is one package rather than a copy per caller because the keying and
// eviction rules are a security control: a divergence between two copies is a
// hole in whichever one falls behind.
//
// Two properties matter beyond simple counting:
//
//   - Multi-key checks. Keying on the client IP alone means a distributed
//     attacker gets an unlimited per-account budget, while a deployment that
//     resolves every request to one address (a reverse proxy whose CIDR was
//     never configured) collapses into a single bucket that one peer can
//     exhaust to lock out every user. Callers therefore pass several keys and
//     a request is refused if any of them is exhausted.
//
//   - Bounded memory. A per-key map with lazy eviction grows without limit
//     for the length of the window, which an attacker rotating source
//     addresses (trivial with an IPv6 /64) turns into a memory-exhaustion
//     primitive. Buckets here are fixed-size counters, swept incrementally on
//     every call, and hard-capped. When the map is full of at-limit buckets
//     and a new key cannot be tracked, Allow fails closed rather than
//     permitting untracked traffic.
package ratelimit

import (
	"strings"
	"sync"
	"time"
)

// DefaultMaxKeys bounds the tracked bucket count. Each bucket is a small
// fixed-size struct, so this ceiling costs single-digit MB at worst.
const DefaultMaxKeys = 50_000

// sweepBudget is how many buckets each call inspects for expiry. Go randomizes
// map iteration order, so repeated small probes sample the whole map and keep
// eviction cost constant per call rather than periodic and unbounded.
const sweepBudget = 8

// evictSample is how many buckets are considered when the map is full and one
// live entry must be dropped.
const evictSample = 16

type bucket struct {
	count int
	reset time.Time
}

// Limiter is a fixed-window counter keyed by arbitrary strings. Callers
// namespace their keys (for example "ip:203.0.113.7", "user:a@b.c") so
// distinct dimensions cannot collide. Safe for concurrent use.
type Limiter struct {
	mu      sync.Mutex
	max     int
	window  time.Duration
	maxKeys int
	buckets map[string]*bucket
	now     func() time.Time
}

// New returns a limiter allowing max events per key per window.
func New(max int, window time.Duration) *Limiter {
	return &Limiter{
		max:     max,
		window:  window,
		maxKeys: DefaultMaxKeys,
		buckets: make(map[string]*bucket),
		now:     time.Now,
	}
}

// Max returns the configured per-key event budget.
func (l *Limiter) Max() int {
	if l == nil {
		return 0
	}
	return l.max
}

// Allow reports whether an event is permitted for every key, and records it
// against all of them when so. Nothing is recorded when any key is exhausted,
// so a saturated bucket cannot burn down the others' budgets.
//
// If the map is at capacity and a new key cannot be allocated, Allow returns
// false (fail closed): better to refuse than to admit untracked traffic that
// would defeat the limiter under a key-flooding attack.
func (l *Limiter) Allow(keys ...string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.allowedLocked(keys) {
		return false
	}
	if !l.recordLocked(keys) {
		return false
	}
	return true
}

// Allowed reports whether an event would be permitted, without recording it.
// Used where the caller records conditionally — the per-account login bucket
// counts failures only, so that a user who knows their own password can never
// be locked out by someone else burning their budget (until the account bucket
// is already exhausted; callers may short-circuit bcrypt when !Allowed).
func (l *Limiter) Allowed(keys ...string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.allowedLocked(keys)
}

// Record counts an event against every key without checking the limit.
// Returns false if a new key could not be allocated (caller may treat as
// throttle). Existing keys are still incremented when possible.
func (l *Limiter) Record(keys ...string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.recordLocked(keys)
}

// Reset clears the buckets for keys, e.g. on a successful authentication.
func (l *Limiter) Reset(keys ...string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, k := range keys {
		delete(l.buckets, k)
	}
}

func (l *Limiter) allowedLocked(keys []string) bool {
	now := l.now()
	l.sweepLocked(now)
	for _, k := range keys {
		b := l.buckets[k]
		if b == nil || !now.Before(b.reset) {
			continue // absent or expired: a fresh window
		}
		if b.count >= l.max {
			return false
		}
	}
	return true
}

// recordLocked increments every key. Returns false if any brand-new key could
// not be inserted because the map is full of non-evictable (at-limit) buckets.
func (l *Limiter) recordLocked(keys []string) bool {
	now := l.now()
	ok := true
	for _, k := range keys {
		b := l.buckets[k]
		if b == nil || !now.Before(b.reset) {
			if b == nil {
				if !l.makeRoomLocked(now) {
					// Fail closed: cannot track this key under key-flood.
					ok = false
					continue
				}
				b = &bucket{}
				l.buckets[k] = b
			}
			b.count = 0
			b.reset = now.Add(l.window)
		}
		b.count++
	}
	return ok
}

// sweepLocked deletes up to sweepBudget expired buckets. Amortized over calls
// this keeps the map proportional to the number of keys actually active in the
// current window.
func (l *Limiter) sweepLocked(now time.Time) {
	n := 0
	for k, b := range l.buckets {
		if n >= sweepBudget {
			return
		}
		n++
		if !now.Before(b.reset) {
			delete(l.buckets, k)
		}
	}
}

// makeRoomLocked ensures there is space for one more bucket, reporting whether
// it succeeded. It first drops every expired bucket; if the map is still full
// of live ones the limiter is under a key-flooding attack and one live bucket
// must go, so that tracking degrades gracefully instead of the process growing
// without limit.
//
// Which one matters. Evicting an arbitrary bucket would hand the flooder a
// rate-limit reset primitive: fill the map, and a near-exhausted bucket — quite
// possibly their own login-user: or unlock-share: bucket — gets dropped and
// starts over. So eviction samples a few buckets and takes the one with the
// LOWEST count, and refuses to evict any bucket that is already at the limit.
// The keys worth protecting are exactly the ones an attacker wants cleared.
func (l *Limiter) makeRoomLocked(now time.Time) bool {
	if len(l.buckets) < l.maxKeys {
		return true
	}
	for k, b := range l.buckets {
		if !now.Before(b.reset) {
			delete(l.buckets, k)
		}
	}
	if len(l.buckets) < l.maxKeys {
		return true
	}
	// Map iteration order is randomized, so a small sample is a fair one.
	victim, best, n := "", 0, 0
	for k, b := range l.buckets {
		if n >= evictSample {
			break
		}
		n++
		if b.count >= l.max {
			continue // never clear a bucket that is doing its job
		}
		if victim == "" || b.count < best {
			victim, best = k, b.count
		}
	}
	if victim == "" {
		return false // every sampled bucket is at the limit; refuse to track more
	}
	delete(l.buckets, victim)
	return true
}

// Key namespaces. These live here, next to the limiter, so the web UI and the
// sync API cannot drift apart on what counts as "the same account" — the two
// surfaces share one limiter instance and must therefore agree on the key.

// LoginIPKey buckets by client IP. Used by every anonymous credential-ish
// endpoint's IP dimension.
func LoginIPKey(ip string) string { return "login-ip:" + ip }

// LoginAccountKey buckets failed logins by account. Normalized the way the
// store compares emails (case-insensitively), otherwise "A@b.c" and "a@b.c"
// would get a budget each.
func LoginAccountKey(email string) string {
	return "login-user:" + strings.ToLower(strings.TrimSpace(email))
}

// ResetAccountKey buckets password-reset requests by target address, so a
// distributed attacker cannot mail-bomb one inbox.
func ResetAccountKey(email string) string {
	return "reset-user:" + strings.ToLower(strings.TrimSpace(email))
}

// ForgotIPKey, UnlockIPKey and TwoFAIPKey give the other anonymous endpoints
// their own per-IP budgets.
//
// Sharing one bucket across login, 2FA, /forgot and share-unlock means a
// population behind a single NAT or CGNAT egress — or any deployment where the
// proxy trust is misconfigured and every request resolves to one address — has
// 20 combined actions per window for everyone. Separate namespaces keep each
// control without coupling them into a self-inflicted outage.
func ForgotIPKey(ip string) string { return "forgot-ip:" + ip }
func UnlockIPKey(ip string) string { return "unlock-ip:" + ip }
func TwoFAIPKey(ip string) string  { return "login2fa-ip:" + ip }

// UnlockShareKey throttles guesses against one published link's password.
func UnlockShareKey(shareID string) string { return "unlock-share:" + shareID }

// EditIPKey throttles anonymous public-note edits per client address.
func EditIPKey(ip string) string { return "anonedit-ip:" + ip }

// EditShareKey throttles anonymous edits against one published link, so a
// single note cannot be hammered from many addresses.
func EditShareKey(shareID string) string { return "anonedit-share:" + shareID }

// TwoFAUserKey throttles second-factor guesses for one user.
func TwoFAUserKey(userID string) string { return "login-2fa:" + userID }

// InviteActorKey throttles share invitations per inviting user.
//
// AddRecipient necessarily distinguishes "no such account" from a successful
// invite — the owner has to be told whether the invitation went anywhere — so
// the response is inherently an account oracle. Hiding it would mean lying to
// the owner about whether their invite worked. Throttling instead keeps the
// oracle while making bulk enumeration impractical, which is the right trade
// here: accounts are admin-created, so the address list is not a signup
// surface.
func InviteActorKey(userID string) string { return "share-invite:" + userID }

// SMTPTestActorKey throttles admin "send test email" diagnostics per admin,
// so a compromised admin session cannot turn the server into a mail cannon.
func SMTPTestActorKey(userID string) string { return "smtp-test:" + userID }

// LinkSendActorKey throttles publish-link emails per sending user: each
// submission (up to 10 recipients) draws one token, bounding outbound mail
// an authenticated account can originate.
func LinkSendActorKey(userID string) string { return "linksend-actor:" + userID }

// PublicShareIPKey throttles unauthenticated public-share page/API GETs per
// client address (CPU protection for markdown/math render and metadata).
func PublicShareIPKey(ip string) string { return "pubshare-ip:" + ip }

// PublicShareIDKey throttles unauthenticated GETs against one share id.
func PublicShareIDKey(shareID string) string { return "pubshare-id:" + shareID }

// KindFromKey returns a short attack-class label from a limiter key prefix for
// audit and alert messages.
func KindFromKey(key string) string {
	switch {
	case strings.HasPrefix(key, "login-ip:"), strings.HasPrefix(key, "login-user:"):
		return "login"
	case strings.HasPrefix(key, "forgot-ip:"), strings.HasPrefix(key, "reset-user:"):
		return "password_reset"
	case strings.HasPrefix(key, "unlock-ip:"), strings.HasPrefix(key, "unlock-share:"):
		return "share_unlock"
	case strings.HasPrefix(key, "login2fa-ip:"), strings.HasPrefix(key, "login-2fa:"):
		return "twofa"
	case strings.HasPrefix(key, "anonedit-ip:"), strings.HasPrefix(key, "anonedit-share:"):
		return "anon_edit"
	case strings.HasPrefix(key, "share-invite:"):
		return "share_invite"
	case strings.HasPrefix(key, "pubshare-ip:"), strings.HasPrefix(key, "pubshare-id:"):
		return "public_share"
	case strings.HasPrefix(key, "smtp-test:"):
		return "smtp_test"
	case strings.HasPrefix(key, "linksend-actor:"):
		return "link_send"
	default:
		return "rate_limit"
	}
}
