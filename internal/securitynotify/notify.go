// Package securitynotify records rate-limit hits to the audit log and optionally
// emails administrators (immediately or as a daily digest).
package securitynotify

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"curtisanalytical.com/noplin/internal/audit"
	"curtisanalytical.com/noplin/internal/email"
	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/settings"
	"curtisanalytical.com/noplin/internal/store"
)

// Setting keys for admin-controlled alert preferences (booleans).
const (
	AlertLoginImmediate       = "alert.login.immediate"
	AlertLoginDaily           = "alert.login.daily"
	AlertPublicShareImmediate = "alert.public_share.immediate"
	AlertPublicShareDaily     = "alert.public_share.daily"
	AlertPasswordResetImm     = "alert.password_reset.immediate"
	AlertPasswordResetDaily   = "alert.password_reset.daily"
	AlertShareUnlockImmediate = "alert.share_unlock.immediate"
	AlertShareUnlockDaily     = "alert.share_unlock.daily"
	AlertTwoFAImmediate       = "alert.twofa.immediate"
	AlertTwoFADaily           = "alert.twofa.daily"
	AlertOtherImmediate       = "alert.other.immediate"
	AlertOtherDaily           = "alert.other.daily"
)

// Notifier fans rate-limit events into audit + optional admin email.
type Notifier struct {
	audit *audit.Logger
	st    store.Store
	set   *settings.Service
	mail  func() email.Sender // dynamic so SMTP settings apply live
	log   *slog.Logger
	app   string
	base  string

	mu      sync.Mutex
	pending map[string]*dayBucket // kind -> counts
	lastDay string                // YYYY-MM-DD UTC of pending
}

type dayBucket struct {
	total int
	ips   map[string]int
}

// New builds a notifier. mail may be nil until wired.
func New(a *audit.Logger, st store.Store, set *settings.Service, log *slog.Logger, appName, baseURL string) *Notifier {
	return &Notifier{
		audit:   a,
		st:      st,
		set:     set,
		log:     log,
		app:     appName,
		base:    baseURL,
		pending: make(map[string]*dayBucket),
	}
}

// SetMailer supplies a factory for the current SMTP sender (may return nil).
func (n *Notifier) SetMailer(fn func() email.Sender) {
	if n != nil {
		n.mail = fn
	}
}

// RateLimitHit records a refused rate-limited request.
func (n *Notifier) RateLimitHit(ctx context.Context, kind, ip, detail string) {
	if n == nil {
		return
	}
	if kind == "" {
		kind = "rate_limit"
	}
	if detail == "" {
		detail = "limit exceeded"
	}
	n.audit.Record(ctx, nil, "", audit.RateLimitHit, kind, detail+"; ip="+ip, ip)

	n.mu.Lock()
	day := time.Now().UTC().Format("2006-01-02")
	if n.lastDay != "" && n.lastDay != day {
		// New day: keep old bucket for digest; ScheduleDaily will flush.
	}
	if n.lastDay == "" {
		n.lastDay = day
	}
	if n.lastDay != day {
		// Rollover without waiting for ticker — snapshot old into pending under old day key handled by flush.
		n.lastDay = day
		n.pending = make(map[string]*dayBucket)
	}
	b := n.pending[kind]
	if b == nil {
		b = &dayBucket{ips: make(map[string]int)}
		n.pending[kind] = b
	}
	b.total++
	if ip != "" {
		b.ips[ip]++
	}
	n.mu.Unlock()

	if n.immediateEnabled(kind) {
		go n.emailImmediate(kind, ip, detail)
	}
}

func (n *Notifier) immediateEnabled(kind string) bool {
	if n.set == nil {
		return false
	}
	key := AlertOtherImmediate
	switch kind {
	case "login":
		key = AlertLoginImmediate
	case "public_share":
		key = AlertPublicShareImmediate
	case "password_reset":
		key = AlertPasswordResetImm
	case "share_unlock":
		key = AlertShareUnlockImmediate
	case "twofa":
		key = AlertTwoFAImmediate
	}
	return n.set.Bool(key, false)
}

func (n *Notifier) dailyEnabled(kind string) bool {
	if n.set == nil {
		return false
	}
	key := AlertOtherDaily
	switch kind {
	case "login":
		key = AlertLoginDaily
	case "public_share":
		key = AlertPublicShareDaily
	case "password_reset":
		key = AlertPasswordResetDaily
	case "share_unlock":
		key = AlertShareUnlockDaily
	case "twofa":
		key = AlertTwoFADaily
	}
	return n.set.Bool(key, false)
}

func (n *Notifier) emailImmediate(kind, ip, detail string) {
	sender := n.sender()
	if sender == nil {
		return
	}
	admins := n.adminEmails()
	if len(admins) == 0 {
		return
	}
	subj := fmt.Sprintf("[%s] Rate limit hit: %s", n.app, kind)
	body := fmt.Sprintf("A rate limit was hit on %s.\n\nType: %s\nIP: %s\nDetail: %s\n\nReview the audit log at %s/admin/audit\n",
		n.app, kind, ip, detail, strings.TrimRight(n.base, "/"))
	for _, to := range admins {
		if err := sender.Send(to, subj, body); err != nil && n.log != nil {
			n.log.Warn("security alert email failed", "to", to, "err", err)
		}
	}
}

// ScheduleDaily runs until ctx is done, emailing a digest once per UTC day for
// kinds with daily alerts enabled.
func (n *Notifier) ScheduleDaily(ctx context.Context) {
	if n == nil {
		return
	}
	// Check hourly; send when the UTC day rolls or at ~01:00.
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	var lastSent string
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			day := time.Now().UTC().Format("2006-01-02")
			hour := time.Now().UTC().Hour()
			if hour >= 1 && lastSent != day {
				n.flushDaily(day)
				lastSent = day
			}
		}
	}
}

func (n *Notifier) flushDaily(day string) {
	n.mu.Lock()
	snap := n.pending
	n.pending = make(map[string]*dayBucket)
	n.lastDay = day
	n.mu.Unlock()
	if len(snap) == 0 {
		return
	}
	sender := n.sender()
	if sender == nil {
		return
	}
	admins := n.adminEmails()
	if len(admins) == 0 {
		return
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Daily rate-limit summary for %s (%s UTC)\n\n", n.app, day)
	any := false
	for kind, bucket := range snap {
		if !n.dailyEnabled(kind) {
			continue
		}
		any = true
		fmt.Fprintf(&b, "%s: %d hits\n", kind, bucket.total)
		// Top IPs (cap 20).
		type pair struct {
			ip string
			n  int
		}
		var top []pair
		for ip, c := range bucket.ips {
			top = append(top, pair{ip, c})
		}
		// simple sort by count desc
		for i := 0; i < len(top); i++ {
			for j := i + 1; j < len(top); j++ {
				if top[j].n > top[i].n {
					top[i], top[j] = top[j], top[i]
				}
			}
		}
		for i, p := range top {
			if i >= 20 {
				break
			}
			fmt.Fprintf(&b, "  %s: %d\n", p.ip, p.n)
		}
		b.WriteByte('\n')
	}
	if !any {
		return
	}
	fmt.Fprintf(&b, "Audit log: %s/admin/audit\n", strings.TrimRight(n.base, "/"))
	subj := fmt.Sprintf("[%s] Daily security rate-limit summary", n.app)
	body := b.String()
	for _, to := range admins {
		if err := sender.Send(to, subj, body); err != nil && n.log != nil {
			n.log.Warn("security daily summary email failed", "to", to, "err", err)
		}
	}
}

func (n *Notifier) sender() email.Sender {
	if n.mail == nil {
		return nil
	}
	return n.mail()
}

func (n *Notifier) adminEmails() []string {
	if n.st == nil {
		return nil
	}
	users, err := n.st.Read().ListUsers(context.Background())
	if err != nil {
		return nil
	}
	var out []string
	for i := range users {
		u := &users[i]
		if u.IsAdmin && u.Enabled && u.Email != "" {
			out = append(out, u.Email)
		}
	}
	return out
}

// AlertSettingsMeta lists checkbox rows for the admin settings UI.
func AlertSettingsMeta() []struct {
	Key, Label string
} {
	return []struct{ Key, Label string }{
		{AlertLoginImmediate, "Login / credential spray — email immediately"},
		{AlertLoginDaily, "Login / credential spray — include in daily summary"},
		{AlertPublicShareImmediate, "Public share GET flood — email immediately"},
		{AlertPublicShareDaily, "Public share GET flood — include in daily summary"},
		{AlertPasswordResetImm, "Password-reset flood — email immediately"},
		{AlertPasswordResetDaily, "Password-reset flood — include in daily summary"},
		{AlertShareUnlockImmediate, "Share unlock brute-force — email immediately"},
		{AlertShareUnlockDaily, "Share unlock brute-force — include in daily summary"},
		{AlertTwoFAImmediate, "2FA guess flood — email immediately"},
		{AlertTwoFADaily, "2FA guess flood — include in daily summary"},
		{AlertOtherImmediate, "Other rate limits — email immediately"},
		{AlertOtherDaily, "Other rate limits — include in daily summary"},
	}
}

// Ensure model import used (admin list).
var _ = model.User{}
