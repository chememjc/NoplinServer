// Package audit records security-relevant actions to an append-only log and
// exposes a paged query for the admin viewer. Recording is best-effort: a
// storage failure is logged and swallowed so it can never break the underlying
// action.
package audit

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"time"

	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/store"
)

// Stable action names. Keep these constant — the admin viewer filters on them.
const (
	LoginSuccess      = "login.success"
	LoginFailure      = "login.failure"
	// RateLimitHit is recorded when a rate limiter refuses a request (login,
	// public share, unlock, etc.). Target is the attack class; detail carries
	// context; IP is the resolved client address.
	RateLimitHit = "security.rate_limit"
	Logout            = "logout"
	// SessionRevoke is a user closing one of their own sessions from /account.
	SessionRevoke = "user.session_revoke"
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
	// ShareSuspend records an owner pausing or resuming a share without
	// deleting it (detail carries suspended=true|false).
	ShareSuspend = "share.suspend"
	// ShareNoteUserAdd/Remove record web-only single-note sharing (type 100).
	ShareNoteUserAdd    = "share.note_user.invite"
	ShareNoteUserRemove = "share.note_user.remove"
	Publish             = "publish"
	Unpublish           = "unpublish"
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
	// UserDataWipe records a full wipe of the caller's owned Joplin items and
	// shares (account credentials are kept).
	UserDataWipe = "user.data_wipe"
	// NotebookDelete records recursive deletion of a notebook subtree.
	NotebookDelete = "notebook.delete"
	// NoteMove records moving a note to a different notebook.
	NoteMove = "note.move"
	SetupConfigured    = "setup.configured"
	// AuditTrim records an admin archiving-and-deleting old audit rows; the
	// target is the archive filename. BackupRun records a manual "backup now";
	// BackupScheduleChange records edits to the runtime backup schedule.
	AuditTrim            = "audit.trim"
	BackupRun            = "backup.run"
	BackupScheduleChange = "backup.schedule_change"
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

// exportBatch bounds how many rows Export loads per store round-trip.
const exportBatch = 500

// Export streams every entry older than cutoff to w as JSON Lines (one
// model.AuditEntry per line), oldest-id first, and returns the row count and
// the highest exported id. Callers pass maxID to DeleteThrough so a delete
// covers exactly the archived set — never rows appended mid-export.
func (a *Logger) Export(ctx context.Context, cutoff int64, w io.Writer) (count, maxID int64, err error) {
	if a == nil || a.st == nil {
		return 0, 0, nil
	}
	enc := json.NewEncoder(w)
	for {
		batch, err := a.st.Read().AuditBefore(ctx, cutoff, maxID, exportBatch)
		if err != nil {
			return count, maxID, err
		}
		for i := range batch {
			if err := enc.Encode(&batch[i]); err != nil {
				return count, maxID, err
			}
			count++
			maxID = batch[i].ID
		}
		if len(batch) < exportBatch {
			return count, maxID, nil
		}
	}
}

// deleteBatch bounds how many rows one DeleteThrough transaction removes, so
// a huge trim never monopolizes the single write connection: other writers
// interleave between batches. A var so tests can shrink it.
var deleteBatch = 5000

// DeleteThrough removes entries older than cutoff with id <= maxID,
// returning the count. Call only after the corresponding Export output is
// durably written. Deletion runs in bounded batches; a failure mid-way
// leaves the remainder for a retry (the archive already holds every row, so
// partial deletion only means harmless re-archival on the next trim).
func (a *Logger) DeleteThrough(ctx context.Context, cutoff, maxID int64) (int64, error) {
	if a == nil || a.st == nil {
		return 0, nil
	}
	var total int64
	for {
		// Find this batch's id boundary; rows are re-read from the low end
		// because earlier batches have already been deleted.
		batch, err := a.st.Read().AuditBefore(ctx, cutoff, 0, deleteBatch)
		if err != nil {
			return total, err
		}
		if len(batch) == 0 {
			return total, nil
		}
		bound := batch[len(batch)-1].ID
		if bound > maxID {
			bound = maxID
		}
		var n int64
		if err := a.st.WriteTx(ctx, func(q store.Q) error {
			var derr error
			n, derr = q.DeleteAuditBefore(ctx, cutoff, bound)
			return derr
		}); err != nil {
			return total, err
		}
		total += n
		// Either the boundary reached the export ceiling, or the last batch
		// was short (nothing left below cutoff): both mean done. n == 0
		// guards against a stall when all remaining rows sit above maxID.
		if bound >= maxID || len(batch) < deleteBatch || n == 0 {
			return total, nil
		}
	}
}
