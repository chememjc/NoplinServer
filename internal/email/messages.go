package email

import (
	"fmt"
	"strings"
)

// SendPasswordReset mails a password-reset link. resetURL is the fully-formed
// link (base URL + /reset/<token>) the recipient clicks. appName is the
// branding-overridable product name shown in the subject and body.
func SendPasswordReset(s Sender, to, resetURL, appName string) error {
	body := fmt.Sprintf(`Someone (hopefully you) requested a password reset for your %s account.

Click the link below to choose a new password. It expires in one hour and can
be used only once.

%s

If you did not request this, you can safely ignore this email; your password
will not change.
`, appName, resetURL)
	return s.Send(to, fmt.Sprintf("Reset your %s password", appName), body)
}

// SendTestEmail mails the admin diagnostic used by the settings page's
// "send test email" check: proof that delivery works plus the server version
// so an operator can confirm which build answered.
func SendTestEmail(s Sender, to, appName, version string) error {
	body := fmt.Sprintf(`This is a test email from your %s server.

Server version: %s

If you received this message, outgoing email is configured correctly.
`, appName, version)
	return s.Send(to, fmt.Sprintf("%s test email", appName), body)
}

// SendUserInvite mails a newly created account its temporary password
// (forced-reset mode): the credential works once, for the web login, which
// immediately requires choosing a new password. loginURL is the fully-formed
// web sign-in link.
func SendUserInvite(s Sender, to, appName, loginURL, tempPassword string) error {
	body := fmt.Sprintf(`An account has been created for you on %s.

Sign in with this email address and the temporary password below. You will be
asked to choose a new password before you can do anything else; the temporary
one stops working the moment you do.

    Email:              %s
    Temporary password: %s

Sign in here:

%s
`, appName, to, tempPassword, loginURL)
	return s.Send(to, fmt.Sprintf("You have been invited to %s", appName), body)
}

// SendUserInviteNoPassword announces a newly created account whose password
// the administrator set directly. Permanent passwords are never emailed —
// the administrator provides it out of band.
func SendUserInviteNoPassword(s Sender, to, appName, loginURL string) error {
	body := fmt.Sprintf(`An account has been created for you on %s.

Sign in with this email address and the password your administrator provides
to you directly (it is not included in this email).

Sign in here:

%s
`, appName, loginURL)
	return s.Send(to, fmt.Sprintf("You have been invited to %s", appName), body)
}

// SendNoteShareNotice mails a recipient that a single note was shared with
// them (web-only note sharing — the note appears directly, no accept step).
// The subject is fixed; the note title (user-controlled) stays in the body.
func SendNoteShareNotice(s Sender, to, ownerEmail, noteTitle, openURL, appName string) error {
	title := strings.TrimSpace(noteTitle)
	if title == "" {
		title = "a note"
	}
	body := fmt.Sprintf(`%s has shared "%s" with you on %s.

Open it here (sign in with your %s account):

%s
`, ownerEmail, title, appName, appName, openURL)
	return s.Send(to, fmt.Sprintf("A note was shared with you on %s", appName), body)
}

// SendShareInvite mails a folder-share invitation. appName is the
// branding-overridable product name shown in the subject and body.
func SendShareInvite(s Sender, to, inviterEmail, folderName, acceptURL, appName string) error {
	folder := strings.TrimSpace(folderName)
	if folder == "" {
		folder = "a notebook"
	}
	body := fmt.Sprintf(`%s has invited you to collaborate on "%s" in %s.

Open %s to accept or decline the invitation:

%s
`, inviterEmail, folder, appName, appName, acceptURL)
	return s.Send(to, fmt.Sprintf("You've been invited to a %s notebook", appName), body)
}

// SendPublishLink mails a published note's public link to one recipient.
// password is included only when the sender opted in ("" = omit). The subject
// is deliberately fixed — no user-controlled fields — so the header-injection
// surface stays closed; the note title and password travel in the body only.
func SendPublishLink(s Sender, to, senderEmail, noteTitle, linkURL, password, appName string) error {
	title := strings.TrimSpace(noteTitle)
	if title == "" {
		title = "a note"
	}
	passwordLine := ""
	closing := "Anyone with this link can view the note."
	if password != "" {
		passwordLine = fmt.Sprintf("\n    Password to open the note: %s\n", password)
		closing = "Anyone with this link and its password can view the note."
	}
	body := fmt.Sprintf(`%s has shared "%s" with you on %s.

View it here:

%s
%s
%s
`, senderEmail, title, appName, linkURL, passwordLine, closing)
	return s.Send(to, fmt.Sprintf("%s: a note has been shared with you", appName), body)
}
