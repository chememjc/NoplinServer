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
