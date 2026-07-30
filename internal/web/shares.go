package web

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"curtisanalytical.com/noplin/internal/audit"
	"curtisanalytical.com/noplin/internal/email"
	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/ratelimit"
	"curtisanalytical.com/noplin/internal/serial"
	"curtisanalytical.com/noplin/internal/service"
	"curtisanalytical.com/noplin/internal/store"
)

// publicURL builds the shareable public link for a published note.
func (h *Handler) publicURL(shareID string) string {
	return strings.TrimRight(h.cfg.BaseURL, "/") + "/shares/" + shareID
}

// shareView is the note-view sharing panel state for a published note.
type shareView struct {
	ID                string
	PublicURL         string
	PasswordProtected bool
	// PasswordAvailable: the password is stored recoverably and the owner may
	// reveal it. False for links protected before recoverable storage existed
	// (hash only) — those show a hint instead of a reveal control.
	PasswordAvailable bool
	// Password is empty except while the owner is revealing it (?reveal=1).
	Password     string
	HasExpiry    bool
	ExpiresLabel string
	Expired      bool
	// Anonymous editing: the link's holder may edit the note body; HasBackup
	// offers the owner the pre-anonymous restore control.
	AllowAnonymousEdit bool
	HasBackup          bool
}

// newShareView renders a Share model into the note-view panel state.
func (h *Handler) newShareView(s *model.Share) *shareView {
	if s == nil {
		return nil
	}
	v := &shareView{
		ID:                 s.ID,
		PublicURL:          h.publicURL(s.ID),
		PasswordProtected:  s.PasswordHash != "",
		PasswordAvailable:  s.PasswordPlain != "",
		AllowAnonymousEdit: s.AllowAnonymousEdit,
	}
	if s.ExpiresTime > 0 {
		v.HasExpiry = true
		v.ExpiresLabel = time.UnixMilli(s.ExpiresTime).UTC().Format("2006-01-02 15:04 UTC")
		v.Expired = h.now() > s.ExpiresTime
	}
	return v
}

// otherShareView is a publish link someone else created over the viewer's
// note (recipient publishing), for the owner's oversight list.
type otherShareView struct {
	View           *shareView
	PublisherEmail string
}

// publishDurations maps the publish form's expiry select values to a duration
// added to "now" (0 => never expires).
var publishDurations = map[string]time.Duration{
	"":      0,
	"never": 0,
	"1h":    time.Hour,
	"1d":    24 * time.Hour,
	"7d":    7 * 24 * time.Hour,
	"30d":   30 * 24 * time.Hour,
}

func (h *Handler) handleNotePublish(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	jopID := r.PathValue("jopID")
	// Unpublish is deliberately NOT gated: turning the feature off must let an
	// admin and users tear existing links down, not freeze them in place.
	if !h.featureEnabled("publishing") {
		h.setFlash(w, "Note publishing is disabled on this server.")
		http.Redirect(w, r, "/notes/"+jopID+"?sharing=1#share", http.StatusSeeOther)
		return
	}
	password := r.PostFormValue("password")
	var expires int64
	if d, ok := publishDurations[r.PostFormValue("expiry")]; ok && d > 0 {
		expires = h.now() + d.Milliseconds()
	}
	if _, err := h.shares.PublishNote(r.Context(), user, jopID, password, expires, r.PostFormValue("allow_edit") != "", true); err != nil {
		h.shareError(w, r, err, "/notes/"+jopID+"?sharing=1#share")
		return
	}
	h.audit.Record(r.Context(), user, "", audit.Publish, jopID, "", h.clientIP(r))
	h.setFlash(w, "Note published.")
	http.Redirect(w, r, "/notes/"+jopID+"?sharing=1#share", http.StatusSeeOther)
}

func (h *Handler) handleNoteUnpublish(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	jopID := r.PathValue("jopID")
	info, err := h.shares.ShareInfoByJopID(r.Context(), user, jopID)
	if err != nil {
		h.shareError(w, r, err, "/notes/"+jopID+"?sharing=1#share")
		return
	}
	if info.NoteShare != nil {
		if err := h.shares.DeleteShare(r.Context(), user, info.NoteShare.ID); err != nil {
			h.shareError(w, r, err, "/notes/"+jopID+"?sharing=1#share")
			return
		}
	}
	h.audit.Record(r.Context(), user, "", audit.Unpublish, jopID, "", h.clientIP(r))
	h.setFlash(w, "Note unpublished.")
	http.Redirect(w, r, "/notes/"+jopID+"?sharing=1#share", http.StatusSeeOther)
}

func (h *Handler) handleNotebookShare(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	jopID := r.PathValue("jopID")
	if !h.featureEnabled("folder_sharing") {
		h.setFlash(w, "Folder sharing is disabled on this server.")
		http.Redirect(w, r, "/notebooks?folder="+jopID+"&sharing=1", http.StatusSeeOther)
		return
	}
	masterKeyID := h.folderMasterKeyID(r.Context(), user.ID, jopID)
	share, err := h.shares.CreateFolderShare(r.Context(), user, jopID, masterKeyID)
	if err != nil {
		h.shareError(w, r, err, "/notebooks?folder="+jopID+"&sharing=1")
		return
	}
	h.audit.Record(r.Context(), user, "", audit.ShareCreate, jopID, "folder", h.clientIP(r))
	if r.PostFormValue("allow_recipient_publish") != "" {
		if err := h.shares.SetAllowRecipientPublish(r.Context(), user, share.ID, true); err != nil {
			h.shareError(w, r, err, "/notebooks?folder="+jopID+"&sharing=1")
			return
		}
		h.audit.Record(r.Context(), user, "", audit.ShareRecipientPublish, share.ID, "allow=true", h.clientIP(r))
	}
	h.setFlash(w, "Notebook shared.")
	http.Redirect(w, r, "/notebooks?folder="+jopID+"&sharing=1", http.StatusSeeOther)
}

// handleNoteRestoreBackup (POST /notes/{jopID}/restore_backup) restores the
// pre-anonymous-edit snapshot of a published note. Only the publish link's
// owner reaches it (viewer-scoped ShareByNote); the write itself goes through
// Items.Save under the session user, so normal write authorization applies.
func (h *Handler) handleNoteRestoreBackup(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	jopID := r.PathValue("jopID")
	back := "/notes/" + jopID + "?sharing=1#share"
	share, err := h.st.Read().ShareByNote(r.Context(), user.ID, jopID)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	if share == nil {
		h.notFound(w, r, "Note not found.")
		return
	}
	backup, err := h.st.Read().ShareEditBackupGet(r.Context(), share.ID)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	if backup == nil {
		h.setFlash(w, "There is no pre-anonymous version to restore.")
		http.Redirect(w, r, back, http.StatusSeeOther)
		return
	}
	doc, err := serial.ParseDoc(backup.Body)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	doc.SetProp("updated_time", serial.FormatTime(h.now()))
	if _, err := h.items.Save(r.Context(), user, jopID+".md", doc.Bytes(), ""); err != nil {
		h.shareError(w, r, err, back)
		return
	}
	if err := h.st.WriteTx(r.Context(), func(q store.Q) error {
		return q.ShareEditBackupDelete(r.Context(), share.ID)
	}); err != nil {
		h.serverError(w, r, err)
		return
	}
	h.audit.Record(r.Context(), user, "", audit.PublishRestore, share.ID, "", h.clientIP(r))
	h.setFlash(w, "Restored the version from before the anonymous edits.")
	http.Redirect(w, r, back, http.StatusSeeOther)
}

// handleShareRecipientPublish (POST /shares/{shareID}/recipient_publish) lets
// the owner toggle whether accepted recipients may publish notes inside the
// share. Turning it off also revokes recipient-created publish links
// (service-side).
func (h *Handler) handleShareRecipientPublish(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	shareID := r.PathValue("shareID")
	allow := r.PostFormValue("allow") != ""
	if err := h.shares.SetAllowRecipientPublish(r.Context(), user, shareID, allow); err != nil {
		h.shareError(w, r, err, "/notebooks?sharing=1")
		return
	}
	h.audit.Record(r.Context(), user, "", audit.ShareRecipientPublish, shareID, "allow="+boolStr(allow), h.clientIP(r))
	if allow {
		h.setFlash(w, "Recipients may now publish notes from this notebook.")
	} else {
		h.setFlash(w, "Recipient publishing disabled; any links recipients created have been removed.")
	}
	http.Redirect(w, r, "/notebooks?sharing=1", http.StatusSeeOther)
}

// handleShareSuspend (POST /shares/{shareID}/suspend) pauses or resumes a
// note-user share (type 100) or publish link (type 1) without deleting it.
// The `suspend` field is "1" to pause, anything else to resume; authorization
// and type restrictions live in Shares.SetSuspended.
func (h *Handler) handleShareSuspend(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	shareID := r.PathValue("shareID")
	back := safeBack(r.PostFormValue("back"), "/notebooks?sharing=1")
	suspend := r.PostFormValue("suspend") == "1"
	if err := h.shares.SetSuspended(r.Context(), user, shareID, suspend); err != nil {
		h.shareError(w, r, err, back)
		return
	}
	h.audit.Record(r.Context(), user, "", audit.ShareSuspend, shareID, "suspended="+boolStr(suspend), h.clientIP(r))
	if suspend {
		h.setFlash(w, "Sharing paused. Recipients lose access until you resume it.")
	} else {
		h.setFlash(w, "Sharing resumed.")
	}
	http.Redirect(w, r, back, http.StatusSeeOther)
}

// folderMasterKeyID best-effort reads a root folder item's master_key_id prop
// for a web-initiated share, so E2EE folders shared from the browser carry
// their key id like client-created shares do. Encrypted folders' props tail
// isn't readable server-side, so this returns "" for them (browser-side
// sharing of an already-encrypted folder is a later phase); unencrypted
// folders with no master_key_id prop also yield "".
func (h *Handler) folderMasterKeyID(ctx context.Context, userID, jopID string) string {
	it, err := h.st.Read().ItemByJopID(ctx, userID, jopID)
	if err != nil || it == nil || it.JopEncryptionApplied {
		return ""
	}
	doc, err := serial.ParseDoc(it.Content)
	if err != nil {
		return ""
	}
	v, _ := doc.GetProp("master_key_id")
	return v
}

func (h *Handler) handleShareUnshare(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	shareID := r.PathValue("shareID")
	// The note page reuses this route to tear down publish links (including
	// recipient-created ones the note's owner may delete); `back` returns
	// there. Same-site absolute paths only (open-redirect guard).
	back := safeBack(r.PostFormValue("back"), "/notebooks?sharing=1")
	if err := h.shares.DeleteShare(r.Context(), user, shareID); err != nil {
		h.shareError(w, r, err, back)
		return
	}
	h.audit.Record(r.Context(), user, "", audit.ShareUnshare, shareID, "", h.clientIP(r))
	h.setFlash(w, "Share removed.")
	http.Redirect(w, r, back, http.StatusSeeOther)
}

func (h *Handler) handleShareInvite(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	shareID := r.PathValue("shareID")
	if !h.featureEnabled("folder_sharing") {
		h.setFlash(w, "Folder sharing is disabled on this server.")
		http.Redirect(w, r, "/notebooks?sharing=1", http.StatusSeeOther)
		return
	}
	if !h.limiter.Allow(ratelimit.InviteActorKey(user.ID)) {
		h.setFlash(w, "Too many invitations sent. Please wait a few minutes and try again.")
		http.Redirect(w, r, "/notebooks?sharing=1", http.StatusSeeOther)
		return
	}
	email := strings.TrimSpace(r.PostFormValue("email"))
	// Deliberate divergence: web invites default to read-only (unchecked box),
	// while the sync-API invite defaults to read-write for Joplin client
	// compatibility (api/shares.go). Do not change either default.
	canWrite := r.PostFormValue("can_write") != ""
	// masterKey is the E2EE folder key sealed to the recipient's public key by
	// the owner's browser (app-share-e2ee.js). The server stores it verbatim.
	masterKey := r.PostFormValue("master_key")
	// An encrypted notebook must never gain a recipient without a sealed key:
	// they could sync the folder but never read it, silently. The browser
	// blocks this with a friendlier message; this is the server-side backstop.
	if share, err := h.st.Read().ShareByID(r.Context(), shareID); err == nil &&
		share != nil && share.MasterKeyID != "" && masterKey == "" {
		h.setFlash(w, "This notebook is encrypted: inviting requires the browser to seal its key (JavaScript enabled, and the recipient must have E2EE keys).")
		http.Redirect(w, r, "/notebooks?sharing=1", http.StatusSeeOther)
		return
	}
	if masterKey != "" {
		if _, ok := validSealedOrReencryptedEntry(masterKey); !ok {
			h.setFlash(w, "The sealed notebook key was malformed; invitation not sent.")
			http.Redirect(w, r, "/notebooks?sharing=1", http.StatusSeeOther)
			return
		}
	}
	if _, err := h.shares.AddRecipient(r.Context(), user, shareID, email, canWrite, masterKey); err != nil {
		h.shareError(w, r, err, "/notebooks?sharing=1")
		return
	}
	h.audit.Record(r.Context(), user, "", audit.ShareInvite, shareID, email, h.clientIP(r))
	h.setFlash(w, "Invitation sent to "+email+".")
	// The invitation email is dispatched by the service-layer notifier (see
	// InviteNotifier), so this path and the sync-API invite path notify alike.
	http.Redirect(w, r, "/notebooks?sharing=1", http.StatusSeeOther)
}

func (h *Handler) handleShareUserAccept(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	// Accepting grants access to the owner's items, so it is a "new sharing
	// happens" action and must be gated like create/invite. Reject and leave
	// stay open: turning the switch off must never trap someone in a share.
	if !h.featureEnabled("folder_sharing") {
		h.setFlash(w, "Folder sharing is disabled on this server.")
		http.Redirect(w, r, "/notebooks?sharing=1", http.StatusSeeOther)
		return
	}
	if err := h.shares.Respond(r.Context(), user, r.PathValue("id"), true); err != nil {
		h.shareError(w, r, err, "/notebooks?sharing=1")
		return
	}
	h.audit.Record(r.Context(), user, "", audit.ShareAccept, r.PathValue("id"), "", h.clientIP(r))
	h.setFlash(w, "Invitation accepted.")
	http.Redirect(w, r, "/notebooks?sharing=1", http.StatusSeeOther)
}

func (h *Handler) handleShareUserReject(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	if err := h.shares.Respond(r.Context(), user, r.PathValue("id"), false); err != nil {
		h.shareError(w, r, err, "/notebooks?sharing=1")
		return
	}
	h.audit.Record(r.Context(), user, "", audit.ShareReject, r.PathValue("id"), "", h.clientIP(r))
	h.setFlash(w, "Invitation rejected.")
	http.Redirect(w, r, "/notebooks?sharing=1", http.StatusSeeOther)
}

func (h *Handler) handleShareUserLeave(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	// Note-share recipients leave from the note page; `back` returns there
	// (same-site absolute paths only — open-redirect guard).
	back := safeBack(r.PostFormValue("back"), "/notebooks?sharing=1")
	if err := h.shares.Leave(r.Context(), user, r.PathValue("id")); err != nil {
		h.shareError(w, r, err, back)
		return
	}
	h.setFlash(w, "You left the share.")
	http.Redirect(w, r, back, http.StatusSeeOther)
}

// handleNoteShareUser (POST /notes/{jopID}/share_user) shares a single note
// with another account (web-only; see Shares.ShareNoteWithUser). Gated on the
// folder-sharing feature — both hand other accounts note content — and
// throttled per inviter like folder invites (same account-oracle reasoning).
func (h *Handler) handleNoteShareUser(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	jopID := r.PathValue("jopID")
	back := "/notes/" + jopID + "?sharing=1#share"
	if !h.featureEnabled("folder_sharing") {
		h.setFlash(w, "Sharing is disabled on this server.")
		http.Redirect(w, r, back, http.StatusSeeOther)
		return
	}
	if !h.limiter.Allow(ratelimit.InviteActorKey(user.ID)) {
		h.setFlash(w, "Too many share invitations; please try again later.")
		http.Redirect(w, r, back, http.StatusSeeOther)
		return
	}
	recipient := strings.TrimSpace(r.PostFormValue("email"))
	canWrite := r.PostFormValue("can_write") != ""
	if _, err := h.shares.ShareNoteWithUser(r.Context(), user, jopID, recipient, canWrite); err != nil {
		h.shareError(w, r, err, back)
		return
	}
	h.audit.Record(r.Context(), user, "", audit.ShareNoteUserAdd, jopID,
		"to="+recipient+" can_write="+boolStr(canWrite), h.clientIP(r))
	if h.featureEnabled("smtp") {
		title := ""
		if it, err := h.st.Read().ItemByJopID(r.Context(), user.ID, jopID); err == nil && it != nil {
			if doc, err := serial.ParseDoc(it.Content); err == nil {
				title = doc.Title
			}
		}
		openURL := strings.TrimRight(h.cfg.BaseURL, "/") + "/notes/" + jopID
		ownerEmail := user.Email
		h.background(r, "note-share", func(ctx context.Context) error {
			if err := email.SendNoteShareNotice(h.mailer, recipient, ownerEmail, title, openURL, h.appName()); err != nil {
				h.log.Warn("web: note-share notice email failed", "err", err)
			}
			return nil
		})
	}
	h.setFlash(w, "Note shared with "+recipient+".")
	http.Redirect(w, r, back, http.StatusSeeOther)
}

// handleShareUserSetMasterKey (POST /share_users/{id}/master_key) lets a share
// owner (re-)seal the E2EE folder key to a recipient who is missing it — e.g.
// invites created before browser-side sealing existed. The sealed value is
// produced in the owner's browser; the server only shape-checks and stores it.
func (h *Handler) handleShareUserSetMasterKey(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	id := r.PathValue("id")
	masterKey := r.PostFormValue("master_key")
	if _, ok := validSealedOrReencryptedEntry(masterKey); !ok {
		h.setFlash(w, "The sealed notebook key was malformed; nothing was sent.")
		http.Redirect(w, r, "/notebooks?sharing=1", http.StatusSeeOther)
		return
	}
	if err := h.shares.SetRecipientMasterKey(r.Context(), user, id, masterKey); err != nil {
		h.shareError(w, r, err, "/notebooks?sharing=1")
		return
	}
	h.audit.Record(r.Context(), user, "", audit.ShareReseal, id, "", h.clientIP(r))
	h.setFlash(w, "Encryption key sent to the recipient.")
	http.Redirect(w, r, "/notebooks?sharing=1", http.StatusSeeOther)
}

// handleShareUserAccess (POST /share_users/{id}/access) lets the share owner
// flip an existing recipient between read-only and read/write.
func (h *Handler) handleShareUserAccess(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	id := r.PathValue("id")
	canWrite := r.PostFormValue("can_write") != ""
	// Only same-site absolute paths may be redirect targets ("//host" and
	// absolute URLs would be open redirects).
	back := safeBack(r.PostFormValue("back"), "/notebooks?sharing=1")
	if err := h.shares.SetRecipientCanWrite(r.Context(), user, id, canWrite); err != nil {
		h.shareError(w, r, err, back)
		return
	}
	h.audit.Record(r.Context(), user, "", audit.ShareAccessChange, id, "can_write="+boolStr(canWrite), h.clientIP(r))
	h.setFlash(w, "Recipient access updated.")
	http.Redirect(w, r, back, http.StatusSeeOther)
}

func (h *Handler) handleShareUserRemove(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	// The note page's person-sharing table reuses this route; `back` returns
	// there (same-site absolute paths only — open-redirect guard).
	back := safeBack(r.PostFormValue("back"), "/notebooks?sharing=1")
	// Identify note-user-share removals for the audit trail before the row
	// disappears (the route also serves folder-share recipient removal,
	// which keeps its historical no-audit behavior).
	id := r.PathValue("id")
	wasNoteShare := false
	if su, err := h.st.Read().ShareUserByID(r.Context(), id); err == nil && su != nil {
		if sh, err := h.st.Read().ShareByID(r.Context(), su.ShareID); err == nil && sh != nil {
			wasNoteShare = sh.Type == model.ShareNoteUser
		}
	}
	if err := h.shares.RemoveShareUser(r.Context(), user, id); err != nil {
		h.shareError(w, r, err, back)
		return
	}
	if wasNoteShare {
		h.audit.Record(r.Context(), user, "", audit.ShareNoteUserRemove, id, "", h.clientIP(r))
	}
	h.setFlash(w, "Recipient removed.")
	http.Redirect(w, r, back, http.StatusSeeOther)
}

// shareError maps a Shares service error to a user-facing status. Known
// domain errors flash a message and redirect back; anything else is a 500.
// safeBack validates a caller-supplied post-action redirect target. It admits
// only same-site absolute paths, rejecting: anything not starting with "/";
// protocol-relative "//host" and the "/\host" backslash variant some browsers
// normalize into it; and any control character (CR/LF header-injection into
// Location). Anything else falls back to def. This is the single open-redirect
// chokepoint for every share/publish action that honors a `back` field.
func safeBack(raw, def string) string {
	if len(raw) < 1 || raw[0] != '/' {
		return def
	}
	if len(raw) >= 2 && (raw[1] == '/' || raw[1] == '\\') {
		return def
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < 0x20 || raw[i] == 0x7f {
			return def
		}
	}
	return raw
}

func (h *Handler) shareError(w http.ResponseWriter, r *http.Request, err error, back string) {
	switch {
	case errors.Is(err, service.ErrUnknownRecipient):
		h.setFlash(w, "No user with that email exists on this server.")
	case errors.Is(err, service.ErrNotFound):
		h.setFlash(w, "That item could not be found.")
	case errors.Is(err, service.ErrForbidden):
		h.setFlash(w, "You are not permitted to do that.")
	case errors.Is(err, service.ErrReadOnlyItem):
		h.setFlash(w, "You have read-only access to this note.")
	case errors.Is(err, service.ErrShareNotAllowed):
		h.setFlash(w, "That sharing action is not allowed.")
	case errors.Is(err, service.ErrDuplicate):
		h.setFlash(w, "That recipient is already invited.")
	default:
		h.serverError(w, r, err)
		return
	}
	http.Redirect(w, r, back, http.StatusSeeOther)
}

// InviteNotifier returns the dispatcher Shares.SetInviteNotifier expects:
// gated on the SMTP feature at send time, run on the bounded background
// pool, never failing the invite. It uses context.Background() because the
// notifier outlives whatever request (if any) triggered the invite.
func (h *Handler) InviteNotifier() func(shareID, recipientEmail, inviterEmail string) {
	return func(shareID, recipientEmail, inviterEmail string) {
		if !h.featureEnabled("smtp") {
			return
		}
		h.backgroundFrom(context.Background(), "share-invite", func(context.Context) error {
			h.sendShareInviteEmail(shareID, recipientEmail, inviterEmail)
			return nil
		})
	}
}

// sendShareInviteEmail sends a share invitation email to the recipient.
// It loads the share and folder title asynchronously and is always best-effort.
func (h *Handler) sendShareInviteEmail(shareID, recipientEmail, inviterEmail string) {
	// Guard against nil mailer (although featureEnabled should have caught this).
	if h.mailer == nil {
		return
	}

	// Create a context with a timeout for this async operation.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Load the share to get the folder ID.
	share, err := h.st.Read().ShareByID(ctx, shareID)
	if err != nil {
		h.log.Warn("sendShareInviteEmail: failed to load share", "shareID", shareID, "err", err)
		return
	}
	if share == nil {
		h.log.Warn("sendShareInviteEmail: share not found", "shareID", shareID)
		return
	}

	// Load the folder item to extract the title.
	folderTitle := ""
	item, err := h.st.Read().ItemByJopID(ctx, share.OwnerID, share.FolderID)
	if err != nil {
		h.log.Warn("sendShareInviteEmail: failed to load folder item", "folderID", share.FolderID, "err", err)
	} else if item != nil {
		// Check if the item is encrypted or parse fails; if so, use default "a notebook".
		if !item.JopEncryptionApplied && len(item.Content) > 0 {
			doc, err := serial.ParseDoc(item.Content)
			if err != nil {
				h.log.Warn("sendShareInviteEmail: failed to parse folder item", "itemID", item.ID, "err", err)
			} else if doc != nil && doc.HasTitle {
				folderTitle = doc.Title
			}
		}
	}

	// Build the accept URL.
	acceptURL := strings.TrimRight(h.cfg.BaseURL, "/") + "/notebooks"

	// Send the email.
	if err := email.SendShareInvite(h.mailer, recipientEmail, inviterEmail, folderTitle, acceptURL, h.appName()); err != nil {
		h.log.Warn("sendShareInviteEmail: failed to send email", "to", recipientEmail, "err", err)
	}
}
