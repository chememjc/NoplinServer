package web

import (
	"context"
	"fmt"
	"net/http"
	"net/mail"
	"strings"

	"curtisanalytical.com/noplin/internal/audit"
	"curtisanalytical.com/noplin/internal/email"
	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/ratelimit"
	"curtisanalytical.com/noplin/internal/serial"
)

// maxLinkSendRecipients caps one send_link submission. Together with the
// per-user LinkSendActorKey budget it bounds the outbound mail a single
// authenticated account can originate through this form.
const maxLinkSendRecipients = 10

// auditDetailMax truncates the recipient list recorded in the audit row, so
// one submission cannot bloat the log while the addresses stay inspectable.
const auditDetailMax = 200

// handleNoteSendLink (POST /notes/{jopID}/send_link) mails a published note's
// public link — optionally including its password — to a short list of
// addresses. Owner-only: ShareByNote is viewer-scoped, so non-owners and
// unpublished notes are indistinguishable (both 404).
func (h *Handler) handleNoteSendLink(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	jopID := r.PathValue("jopID")
	back := "/notes/" + jopID + "?sharing=1#share"
	flashBack := func(msg string) {
		h.setFlash(w, msg)
		http.Redirect(w, r, back, http.StatusSeeOther)
	}
	if !h.featureEnabled("smtp") {
		flashBack("Email is not configured on this server.")
		return
	}
	share, err := h.st.Read().ShareByNote(r.Context(), user.ID, jopID)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	if share == nil {
		h.notFound(w, r, "Note not found.")
		return
	}
	// This lookup is owner-scoped and so bypasses the public chokepoint;
	// refuse to email a link that would 404 for the recipient.
	if share.Suspended {
		flashBack("This link is paused. Resume it before emailing.")
		return
	}

	// Every entry must parse as an address (net/mail rejects CR/LF and other
	// header-injection shapes); one bad entry rejects the whole batch, so a
	// typo never silently drops a recipient.
	var recipients []string
	seen := map[string]bool{}
	for _, raw := range strings.Split(r.PostFormValue("emails"), ",") {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		addr, err := mail.ParseAddress(raw)
		if err != nil || !strings.Contains(addr.Address, "@") {
			flashBack("Invalid email address: " + raw + " — nothing was sent.")
			return
		}
		key := strings.ToLower(addr.Address)
		if seen[key] {
			continue
		}
		seen[key] = true
		recipients = append(recipients, addr.Address)
	}
	if len(recipients) == 0 {
		flashBack("Enter at least one email address.")
		return
	}
	if len(recipients) > maxLinkSendRecipients {
		flashBack("At most 10 addresses per send.")
		return
	}
	if !h.limiter.Allow(ratelimit.LinkSendActorKey(user.ID)) {
		flashBack("Too many link emails sent; try again later.")
		return
	}

	// A legacy hash-only link (protected before recoverable storage existed)
	// has no password to include, whatever the checkbox says. Stored values
	// are sealed at rest, so decode through the service helper.
	password := ""
	if r.PostFormValue("include_password") != "" && share.PasswordPlain != "" {
		pw, err := h.shares.RevealPassword(share.PasswordPlain)
		if err != nil {
			h.serverError(w, r, err)
			return
		}
		password = pw
	}

	// Note title, best-effort: the email falls back to "a note" when the item
	// is missing, encrypted or unparseable.
	title := ""
	if it, err := h.st.Read().ItemByJopID(r.Context(), user.ID, jopID); err == nil &&
		it != nil && !it.JopEncryptionApplied {
		if doc, err := serial.ParseDoc(it.Content); err == nil {
			title = doc.Title
		}
	}

	linkURL := h.publicURL(share.ID)
	senderEmail := user.Email
	appName := h.appName()
	h.background(r, "publish-link", func(context.Context) error {
		// Guard against nil mailer (although featureEnabled should have
		// caught this).
		if h.mailer == nil {
			return nil
		}
		for _, to := range recipients {
			if err := email.SendPublishLink(h.mailer, to, senderEmail, title, linkURL, password, appName); err != nil {
				h.log.Warn("handleNoteSendLink: failed to send email", "to", to, "err", err)
			}
		}
		return nil
	})

	detail := fmt.Sprintf("count=%d,%s", len(recipients), strings.Join(recipients, ","))
	if len(detail) > auditDetailMax {
		detail = detail[:auditDetailMax]
	}
	h.audit.Record(r.Context(), user, "", audit.PublishLinkSent, jopID, detail, h.clientIP(r))
	flashBack(fmt.Sprintf("Link emailed to %d address(es).", len(recipients)))
}
