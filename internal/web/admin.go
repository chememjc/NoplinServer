package web

import (
	"errors"
	"net/http"
	"sort"
	"strings"

	"golang.org/x/crypto/bcrypt"

	"curtisanalytical.com/noplin/internal/audit"
	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/store"
)

// bcryptCost mirrors cmd/noplin/user.go so passwords set via the web UI and
// the CLI are interchangeable.
const bcryptCost = 12

type adminUsersData struct {
	Users []model.User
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
	h.render(w, r, http.StatusOK, "admin_users.html", "Users", user, sess,
		adminUsersData{Users: users, Self: user.ID, TwoFA: h.featureEnabled("twofa")})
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
	if email == "" || password == "" {
		h.setFlash(w, "Email and password are required.")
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
		ID:           model.NewID(),
		Email:        email,
		PasswordHash: string(hash),
		IsAdmin:      r.PostFormValue("admin") != "",
		Enabled:      true,
		CreatedTime:  now,
		UpdatedTime:  now,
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
	h.audit.Record(r.Context(), user, "", audit.UserCreate, email, "admin="+boolStr(u.IsAdmin), h.clientIP(r))
	h.setFlash(w, "Created user "+email+".")
	http.Redirect(w, r, "/admin/users", http.StatusSeeOther)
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
		return q.UpdateUser(r.Context(), target)
	})
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	if found {
		act := audit.UserDisable
		if nowEnabled {
			act = audit.UserEnable
		}
		h.audit.Record(r.Context(), user, "", act, email, "", h.clientIP(r))
	}
	http.Redirect(w, r, "/admin/users", http.StatusSeeOther)
}

func (h *Handler) handleAdminUserPassword(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	id := r.PathValue("id")
	password := r.PostFormValue("password")
	if password == "" {
		h.setFlash(w, "New password is required.")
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
		target.UpdatedTime = h.now()
		return q.UpdateUser(r.Context(), target)
	})
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	h.audit.Record(r.Context(), user, "", audit.UserPassword, email, "", h.clientIP(r))
	h.setFlash(w, "Password reset.")
	http.Redirect(w, r, "/admin/users", http.StatusSeeOther)
}

type adminBackupData struct {
	Dir     string
	CanRun  bool
	Enabled bool
}

func (h *Handler) handleAdminBackup(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	if h.backupNow == nil {
		h.notFound(w, r, "Backups are not configured.")
		return
	}
	h.render(w, r, http.StatusOK, "admin_backup.html", "Backup", user, sess,
		adminBackupData{Dir: h.cfg.Backup.Dir, CanRun: true, Enabled: h.cfg.Backup.Enabled})
}

func (h *Handler) handleAdminBackupRun(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	if h.backupNow == nil {
		h.notFound(w, r, "Backups are not configured.")
		return
	}
	path, err := h.backupNow(r.Context())
	if err != nil {
		h.setFlash(w, "Backup failed: "+err.Error())
	} else {
		h.setFlash(w, "Backup written to "+path)
	}
	http.Redirect(w, r, "/admin/backup", http.StatusSeeOther)
}
