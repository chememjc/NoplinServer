// Package audit records security-relevant actions to an append-only log and
// exposes a paged query for the admin viewer. Recording is best-effort: a
// storage failure is logged and swallowed so it can never break the underlying
// action.
package audit

import (
	"context"
	"log/slog"
	"time"

	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/store"
)

// Stable action names. Keep these constant — the admin viewer filters on them.
const (
	LoginSuccess      = "login.success"
	LoginFailure      = "login.failure"
	Logout            = "logout"
	TwoFAEnroll       = "twofa.enroll"
	TwoFADisable      = "twofa.disable"
	TwoFAReset        = "twofa.reset"
	TwoFARequire      = "twofa.require"
	ShareCreate       = "share.create"
	ShareInvite       = "share.invite"
	ShareReseal       = "share.reseal"
	ShareAccept       = "share.accept"
	ShareReject       = "share.reject"
	ShareUnshare      = "share.unshare"
	ShareAccessChange = "share.access_change"
	// ShareRecipientPublish records the owner toggling whether accepted
	// recipients may publish notes inside a folder share.
	ShareRecipientPublish = "share.recipient_publish"
	// ShareNoteUserAdd/Remove record web-only single-note sharing (type 100).
	ShareNoteUserAdd    = "share.note_user.invite"
	ShareNoteUserRemove = "share.note_user.remove"
	Publish   = "publish"
	Unpublish = "unpublish"
	// PublishAnonEdit records an anonymous edit through a public link (nil
	// actor; the share id is the target). PublishRestore records the owner
	// restoring the pre-anonymous undo snapshot.
	PublishAnonEdit = "publish.anon_edit"
	PublishRestore  = "publish.restore_backup"
	// PublishLinkSent records the owner emailing a published note's public
	// link (see the web UI's send_link handler).
	PublishLinkSent = "publish.link_sent"
	UserCreate      = "admin.user.create"
	UserDisable     = "admin.user.disable"
	UserEnable      = "admin.user.enable"
	UserPassword    = "admin.user.password_reset"
	UserInviteSent  = "admin.user.invite_sent"
	UserForceReset  = "admin.user.force_reset"
	// UserPasswordChange is the self-service change on /account/password
	// (distinct from an admin reset and from the emailed-token reset).
	UserPasswordChange = "user.password_change"
	SettingsChange     = "settings.change"
	BrandingChange     = "branding.change"
	QuotaChange        = "quota.change"
	SMTPChange         = "smtp.change"
	SMTPTest           = "smtp.test"
	MigrationRun       = "db.migration"
	JEXImport          = "jex.import"
	JEXExport          = "jex.export"
	SetupConfigured    = "setup.configured"
)

// Logger appends and queries audit rows.
type Logger struct {
	st  store.Store
	log *slog.Logger
	now func() int64
}

// New builds an audit logger. A nil store yields a no-op logger (Record does
// nothing), which keeps optional wiring simple.
func New(st store.Store, log *slog.Logger) *Logger {
	return &Logger{st: st, log: log, now: func() int64 { return time.Now().UnixMilli() }}
}

// Record appends one audit entry, best-effort. actor may be nil (e.g. a failed
// login), in which case actorEmail still identifies the attempted account.
func (a *Logger) Record(ctx context.Context, actor *model.User, actorEmail, action, target, detail, ip string) {
	if a == nil || a.st == nil {
		return
	}
	e := &model.AuditEntry{
		ActorEmail:  actorEmail,
		Action:      action,
		Target:      target,
		Detail:      detail,
		IP:          ip,
		CreatedTime: a.now(),
	}
	if actor != nil {
		e.ActorUserID = actor.ID
		if e.ActorEmail == "" {
			e.ActorEmail = actor.Email
		}
	}
	// Detach from the request cancellation so an audit row still lands if the
	// client disconnects right after the action committed.
	wctx := context.WithoutCancel(ctx)
	if err := a.st.WriteTx(wctx, func(q store.Q) error { return q.AppendAudit(wctx, e) }); err != nil {
		if a.log != nil {
			a.log.Error("audit: append failed", "action", action, "err", err)
		}
	}
}

// Query returns a page of audit rows (newest first) matching f.
func (a *Logger) Query(ctx context.Context, f store.AuditFilter) ([]model.AuditEntry, error) {
	if a == nil || a.st == nil {
		return nil, nil
	}
	return a.st.Read().AuditPage(ctx, f)
}
