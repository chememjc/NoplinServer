package web

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	"curtisanalytical.com/noplin/internal/audit"
	"curtisanalytical.com/noplin/internal/backup"
	// Aliased: several handlers here bind "email" as a local variable.
	mail "curtisanalytical.com/noplin/internal/email"
	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/settings"
	"curtisanalytical.com/noplin/internal/store"
)

// bcryptCost mirrors cmd/noplin/user.go so passwords set via the web UI and
// the CLI are interchangeable.
const bcryptCost = 12

// adminUserRow is a user plus its sizes pre-rendered in MB for the table
// (the stored values stay in bytes; see formatMB/parseMB).
type adminUserRow struct {
	model.User
	TotalSizeMB    string
	MaxTotalSizeMB string
	Created        string
}

type adminUsersData struct {
	Users []adminUserRow
	Self  string
	TwoFA bool // 2FA globally available (show columns/controls)
}

func (h *Handler) handleAdminUsers(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	users, err := h.st.Read().ListUsers(r.Context())
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	sort.Slice(users, func(i, j int) bool {
		return strings.ToLower(users[i].Email) < strings.ToLower(users[j].Email)
	})
	rows := make([]adminUserRow, 0, len(users))
	for _, u := range users {
		rows = append(rows, adminUserRow{
			User:           u,
			TotalSizeMB:    formatMB(u.TotalSize),
			MaxTotalSizeMB: formatMB(u.MaxTotalSize),
			Created:        formatTimeMS(u.CreatedTime),
		})
	}
	h.render(w, r, http.StatusOK, "admin_users.html", "Users", user, sess,
		adminUsersData{Users: rows, Self: user.ID, TwoFA: h.featureEnabled("twofa")})
}

// handleAdminUser2FAReset clears a user's 2FA entirely (lockout recovery).
func (h *Handler) handleAdminUser2FAReset(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	id := r.PathValue("id")
	if err := h.twofa.AdminReset(r.Context(), id); err != nil {
		h.serverError(w, r, err)
		return
	}
	h.audit.Record(r.Context(), user, "", audit.TwoFAReset, id, "", h.clientIP(r))
	h.setFlash(w, "Two-factor authentication reset for the user.")
	http.Redirect(w, r, "/admin/users", http.StatusSeeOther)
}

// handleAdminUser2FARequire toggles the admin "require 2FA" flag for a user.
// When required and not yet enabled, the user is forced to enroll on next login.
func (h *Handler) handleAdminUser2FARequire(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	id := r.PathValue("id")
	required := r.PostFormValue("required") != ""
	if err := h.twofa.SetRequired(r.Context(), id, required); err != nil {
		h.serverError(w, r, err)
		return
	}
	h.audit.Record(r.Context(), user, "", audit.TwoFARequire, id, "required="+boolStr(required), h.clientIP(r))
	if required {
		h.setFlash(w, "Two-factor authentication is now required for the user.")
	} else {
		h.setFlash(w, "Two-factor authentication requirement removed.")
	}
	http.Redirect(w, r, "/admin/users", http.StatusSeeOther)
}

func (h *Handler) handleAdminUserCreate(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	email := strings.TrimSpace(r.PostFormValue("email"))
	password := r.PostFormValue("password")
	forceReset := r.PostFormValue("force_reset") != ""
	if email == "" {
		h.setFlash(w, "Email is required.")
		http.Redirect(w, r, "/admin/users", http.StatusSeeOther)
		return
	}
	if forceReset {
		// Temporary-password mode: the server generates the credential. An
		// admin-typed password combined with the checkbox would be ambiguous
		// (is it meant to be temporary or not?), so refuse it outright.
		if password != "" {
			h.setFlash(w, "Leave the password empty when requiring a change at first login — the server generates a temporary one.")
			http.Redirect(w, r, "/admin/users", http.StatusSeeOther)
			return
		}
		var err error
		password, err = randomPassword(tempPasswordLen)
		if err != nil {
			h.serverError(w, r, err)
			return
		}
	} else if password == "" {
		h.setFlash(w, "Email and password are required.")
		http.Redirect(w, r, "/admin/users", http.StatusSeeOther)
		return
	}
	// Admin-created accounts must meet the live password policy; the sync API
	// accepts that password as a single factor.
	if err := h.passwordPolicyError(password); err != nil {
		h.setFlash(w, err.Error())
		http.Redirect(w, r, "/admin/users", http.StatusSeeOther)
		return
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcryptCost)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	now := h.now()
	u := &model.User{
		ID:                 model.NewID(),
		Email:              email,
		PasswordHash:       string(hash),
		IsAdmin:            r.PostFormValue("admin") != "",
		Enabled:            true,
		MustChangePassword: forceReset,
		CreatedTime:        now,
		UpdatedTime:        now,
	}
	err = h.st.WriteTx(r.Context(), func(q store.Q) error { return q.CreateUser(r.Context(), u) })
	if errors.Is(err, store.ErrDuplicate) {
		h.setFlash(w, "A user with that email already exists.")
		http.Redirect(w, r, "/admin/users", http.StatusSeeOther)
		return
	}
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	h.audit.Record(r.Context(), user, "", audit.UserCreate, email,
		"admin="+boolStr(u.IsAdmin)+" force_reset="+boolStr(forceReset), h.clientIP(r))

	// Invite email. The temporary password may be emailed (it dies at first
	// login); a permanent one is NEVER emailed — the no-password variant tells
	// the user their administrator provides it out of band. With SMTP off in
	// temporary mode the credential still has to reach the admin somehow: show
	// it exactly once via the self-clearing flash.
	switch {
	case h.featureEnabled("smtp") && forceReset:
		temp := password
		h.background(r, "user-invite", func(ctx context.Context) error {
			return mail.SendUserInvite(h.mailer, u.Email, h.appName(), h.loginURL(), temp)
		})
		h.audit.Record(r.Context(), user, "", audit.UserInviteSent, email, "mode=temp_password", h.clientIP(r))
		h.setFlash(w, "Created user "+email+". A temporary password has been emailed to them.")
	case h.featureEnabled("smtp"):
		h.background(r, "user-invite", func(ctx context.Context) error {
			return mail.SendUserInviteNoPassword(h.mailer, u.Email, h.appName(), h.loginURL())
		})
		h.audit.Record(r.Context(), user, "", audit.UserInviteSent, email, "mode=no_password", h.clientIP(r))
		h.setFlash(w, "Created user "+email+". They have been emailed a sign-in link; give them the password directly.")
	case forceReset:
		h.setFlash(w, "Created user "+email+". Email is not configured, so their temporary password is shown once, only to you — deliver it securely: "+password)
	default:
		h.setFlash(w, "Created user "+email+".")
	}
	http.Redirect(w, r, "/admin/users", http.StatusSeeOther)
}

// tempPasswordLen is the length of server-generated temporary passwords:
// 16 alphanumerics ≈ 95 bits of entropy, far beyond online-guessing reach.
const tempPasswordLen = 16

// randomPassword generates an alphanumeric password with crypto/rand,
// using rejection sampling so every character is uniformly distributed.
func randomPassword(n int) (string, error) {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	out := make([]byte, 0, n)
	buf := make([]byte, 1)
	for len(out) < n {
		if _, err := rand.Read(buf); err != nil {
			return "", err
		}
		// 62*4 = 248: accept only bytes below the largest multiple of 62 so
		// the modulo cannot bias toward the alphabet's start.
		if buf[0] >= 248 {
			continue
		}
		out = append(out, alphabet[buf[0]%62])
	}
	return string(out), nil
}

// loginURL is the absolute web sign-in link used in invite emails.
func (h *Handler) loginURL() string {
	return strings.TrimRight(h.cfg.BaseURL, "/") + "/login"
}

// boolStr renders a bool as "true"/"false" for audit detail strings.
func boolStr(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

func (h *Handler) handleAdminUserToggle(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	id := r.PathValue("id")
	if id == user.ID {
		h.setFlash(w, "You cannot disable your own account.")
		http.Redirect(w, r, "/admin/users", http.StatusSeeOther)
		return
	}
	var email string
	var nowEnabled bool
	found := false
	err := h.st.WriteTx(r.Context(), func(q store.Q) error {
		target, err := q.UserByID(r.Context(), id)
		if err != nil {
			return err
		}
		if target == nil {
			return nil
		}
		found = true
		target.Enabled = !target.Enabled
		target.UpdatedTime = h.now()
		email, nowEnabled = target.Email, target.Enabled
		if err := q.UpdateUser(r.Context(), target); err != nil {
			return err
		}
		// Disabling must evict every live session so a re-enable does not
		// resurrect stolen API/web tokens.
		if !target.Enabled {
			return q.DeleteSessionsByUser(r.Context(), target.ID)
		}
		return nil
	})
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	if found {
		act := audit.UserDisable
		detail := ""
		if nowEnabled {
			act = audit.UserEnable
		} else {
			detail = "sessions_revoked=true"
		}
		h.audit.Record(r.Context(), user, "", act, email, detail, h.clientIP(r))
	}
	http.Redirect(w, r, "/admin/users", http.StatusSeeOther)
}

// handleAdminUserForceReset flags must-change without setting a new password.
func (h *Handler) handleAdminUserForceReset(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	id := r.PathValue("id")
	var email string
	err := h.st.WriteTx(r.Context(), func(q store.Q) error {
		target, err := q.UserByID(r.Context(), id)
		if err != nil || target == nil {
			return err
		}
		email = target.Email
		target.MustChangePassword = true
		target.UpdatedTime = h.now()
		if err := q.UpdateUser(r.Context(), target); err != nil {
			return err
		}
		return q.DeleteSessionsByUser(r.Context(), target.ID)
	})
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	if id == user.ID {
		if err := h.reissueSession(w, r, user); err != nil {
			h.serverError(w, r, err)
			return
		}
	}
	h.audit.Record(r.Context(), user, "", audit.UserForceReset, email, "set=true", h.clientIP(r))
	h.setFlash(w, "User must change password at next web sign-in (sync blocked until then).")
	http.Redirect(w, r, "/admin/users", http.StatusSeeOther)
}

// handleAdminUsersForceResetAll flags must-change for every account.
func (h *Handler) handleAdminUsersForceResetAll(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	if r.PostFormValue("confirm") != "1" {
		h.setFlash(w, "Confirm the bulk password-change requirement first.")
		http.Redirect(w, r, "/admin/users", http.StatusSeeOther)
		return
	}
	var n int
	err := h.st.WriteTx(r.Context(), func(q store.Q) error {
		users, err := q.ListUsers(r.Context())
		if err != nil {
			return err
		}
		now := h.now()
		for i := range users {
			u := &users[i]
			u.MustChangePassword = true
			u.UpdatedTime = now
			if err := q.UpdateUser(r.Context(), u); err != nil {
				return err
			}
			if err := q.DeleteSessionsByUser(r.Context(), u.ID); err != nil {
				return err
			}
			n++
		}
		return nil
	})
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	// Re-issue admin session so they are not locked out mid-click.
	if err := h.reissueSession(w, r, user); err != nil {
		h.serverError(w, r, err)
		return
	}
	// Keep must-change on the admin so they still rotate their own password.
	user.MustChangePassword = true
	h.audit.Record(r.Context(), user, "", audit.UserForceReset, "all", "count="+strconv.Itoa(n), h.clientIP(r))
	h.setFlash(w, "All users must change password at next web sign-in. Sync clients are blocked until each user completes that change.")
	http.Redirect(w, r, "/admin/users", http.StatusSeeOther)
}

func (h *Handler) handleAdminUserPassword(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	id := r.PathValue("id")
	password := r.PostFormValue("password")
	forceReset := r.PostFormValue("force_reset") != ""
	if err := h.passwordPolicyError(password); err != nil {
		h.setFlash(w, err.Error())
		http.Redirect(w, r, "/admin/users", http.StatusSeeOther)
		return
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcryptCost)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	var email string
	err = h.st.WriteTx(r.Context(), func(q store.Q) error {
		target, err := q.UserByID(r.Context(), id)
		if err != nil {
			return err
		}
		if target == nil {
			return nil
		}
		email = target.Email
		target.PasswordHash = string(hash)
		target.MustChangePassword = forceReset
		target.UpdatedTime = h.now()
		if err := q.UpdateUser(r.Context(), target); err != nil {
			return err
		}
		// An admin-initiated reset is the break-glass response to a
		// compromised account. Without this the attacker's existing session
		// keeps working for the remainder of its TTL (12h by default) and
		// keeps syncing the victim's entire notebook. The self-service reset
		// path already does this (see passwordreset.go).
		return q.DeleteSessionsByUser(r.Context(), target.ID)
	})
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	// If the admin just reset their OWN password, the revocation above killed
	// the session serving this request; re-issue it rather than bouncing them.
	if id == user.ID {
		if err := h.reissueSession(w, r, user); err != nil {
			h.serverError(w, r, err)
			return
		}
	}
	h.audit.Record(r.Context(), user, "", audit.UserPassword, email, "force_reset="+boolStr(forceReset), h.clientIP(r))
	if forceReset {
		h.audit.Record(r.Context(), user, "", audit.UserForceReset, email, "set=true", h.clientIP(r))
		h.setFlash(w, "Password reset. The user must choose a new one at their next sign-in.")
	} else {
		h.setFlash(w, "Password reset.")
	}
	http.Redirect(w, r, "/admin/users", http.StatusSeeOther)
}

// backupScheduleInfo is the one source of truth for schedule display, shared
// by the admin backup page and the account page. LastStatus is admin-only
// detail — account rendering must never emit it (nor Dir, nor any path).
type backupScheduleInfo struct {
	Available     bool
	Enabled       bool
	IntervalValue int64
	IntervalUnit  string // "hours" | "days"
	AnchorTime    string // "HH:MM"
	LastRun       string // formatted; "" = never
	NextRun       string // formatted; "" = disabled/unavailable
	LastStatus    string
}

// backupScheduleInfo resolves the effective schedule the same way the
// scheduler's provider does (settings over config defaults), so what the
// pages show is exactly what the running loop will do.
func (h *Handler) backupScheduleInfo() backupScheduleInfo {
	info := backupScheduleInfo{Available: h.backupNow != nil}
	if !info.Available {
		return info
	}
	fallback, err := h.cfg.BackupInterval()
	if err != nil || fallback <= 0 {
		fallback = 24 * time.Hour
	}
	enabled := h.settings.Bool(settings.BackupEnabled, h.cfg.Backup.Enabled)
	s, err := backup.ScheduleFromValues(
		enabled,
		h.settings.Int(settings.BackupIntervalValue, 0),
		h.settings.String(settings.BackupIntervalUnit, ""),
		h.settings.String(settings.BackupAnchorTime, ""),
		fallback)
	if err != nil {
		// Fall back to the config interval but honor the stored enabled flag:
		// bad interval rows must never silently re-arm scheduling an admin
		// turned off.
		s = backup.Schedule{Enabled: enabled, Interval: fallback, AnchorHour: 2}
	}
	info.Enabled = s.Enabled
	info.AnchorTime = fmt.Sprintf("%02d:%02d", s.AnchorHour, s.AnchorMin)
	// Present the interval in the largest whole unit. Admin-saved schedules
	// round-trip exactly; a config-fallback interval that isn't a whole
	// number of hours (e.g. "90m") displays rounded up and would persist as
	// the rounded value if re-saved.
	if s.Interval%(24*time.Hour) == 0 {
		info.IntervalValue, info.IntervalUnit = int64(s.Interval/(24*time.Hour)), "days"
	} else {
		info.IntervalValue, info.IntervalUnit = int64((s.Interval+time.Hour-1)/time.Hour), "hours"
	}
	info.LastRun = formatTimeMS(h.settings.Int(settings.BackupLastRunMS, 0))
	if s.Enabled {
		if next := backup.NextRun(time.Now(), s); !next.IsZero() {
			info.NextRun = formatTimeMS(next.UnixMilli())
		}
	}
	info.LastStatus = h.settings.String(settings.BackupLastStatus, "")
	return info
}

type adminBackupData struct {
	Dir      string
	CanRun   bool
	Schedule backupScheduleInfo
}

func (h *Handler) handleAdminBackup(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	if h.backupNow == nil {
		h.notFound(w, r, "Backups are not configured.")
		return
	}
	h.render(w, r, http.StatusOK, "admin_backup.html", "Backup", user, sess,
		adminBackupData{Dir: h.cfg.Backup.Dir, CanRun: true, Schedule: h.backupScheduleInfo()})
}

func (h *Handler) handleAdminBackupRun(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	if h.backupNow == nil {
		h.notFound(w, r, "Backups are not configured.")
		return
	}
	path, err := h.backupNow(r.Context())
	if err != nil {
		h.audit.Record(r.Context(), user, "", audit.BackupRun, "", "result=error "+err.Error(), h.clientIP(r))
		h.setFlash(w, "Backup failed: "+err.Error())
	} else {
		h.audit.Record(r.Context(), user, "", audit.BackupRun, path, "result=ok", h.clientIP(r))
		h.setFlash(w, "Backup written to "+path)
	}
	http.Redirect(w, r, "/admin/backup", http.StatusSeeOther)
}

// handleAdminBackupSchedule validates and persists the runtime backup
// schedule. The four keys are written only here — validated together, never
// through the generic settings handler — and reject-not-clamp: any invalid
// field leaves every stored value untouched.
func (h *Handler) handleAdminBackupSchedule(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	if h.backupNow == nil {
		h.notFound(w, r, "Backups are not configured.")
		return
	}
	enabled := r.PostFormValue("enabled") != ""
	unit := r.PostFormValue("interval_unit")
	value, err := strconv.ParseInt(r.PostFormValue("interval_value"), 10, 64)
	if err != nil {
		h.setFlash(w, "Backup interval must be a whole number.")
		http.Redirect(w, r, "/admin/backup", http.StatusSeeOther)
		return
	}
	anchor := r.PostFormValue("anchor_time")
	// Validate the whole tuple through the same code the scheduler uses.
	if _, err := backup.ScheduleFromValues(enabled, value, unit, anchor, 0); err != nil {
		h.setFlash(w, "Invalid backup schedule: interval must be 1–744 hours or 1–31 days, time must be HH:MM.")
		http.Redirect(w, r, "/admin/backup", http.StatusSeeOther)
		return
	}
	if anchor == "" {
		anchor = "02:00"
	}
	ctx := r.Context()
	// One transaction: a mid-sequence failure must not persist a torn tuple
	// (e.g. a new value with the old unit — a schedule nobody chose).
	if err := h.settings.SetMany(ctx, map[string]string{
		settings.BackupEnabled:       strconv.FormatBool(enabled),
		settings.BackupIntervalValue: strconv.FormatInt(value, 10),
		settings.BackupIntervalUnit:  unit,
		settings.BackupAnchorTime:    anchor,
	}); err != nil {
		h.serverError(w, r, err)
		return
	}
	detail := fmt.Sprintf("enabled=%t interval=%d %s anchor=%s", enabled, value, unit, anchor)
	h.audit.Record(ctx, user, "", audit.BackupScheduleChange, "backup", detail, h.clientIP(r))
	h.setFlash(w, "Backup schedule updated.")
	http.Redirect(w, r, "/admin/backup", http.StatusSeeOther)
}
