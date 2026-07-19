package email

import (
	"fmt"
	"strings"
)

// SendPasswordReset mails a password-reset link. resetURL is the fully-formed
// link (base URL + /reset/<token>) the recipient clicks.
func SendPasswordReset(s Sender, to, resetURL string) error {
	body := fmt.Sprintf(`Someone (hopefully you) requested a password reset for your Noplin account.

Click the link below to choose a new password. It expires in one hour and can
be used only once.

%s

If you did not request this, you can safely ignore this email; your password
will not change.
`, resetURL)
	return s.Send(to, "Reset your Noplin password", body)
}

// SendShareInvite mails a folder-share invitation. It is exposed as a hook the
// sharing flow COULD call once wired; the web share handlers do not currently
// invoke it (the sharing service is owned elsewhere), so this exists so that
// wiring is a one-line change when that integration lands.
//
// TODO(sharing): call SendShareInvite from the share-invitation handler once
// the shares service exposes the recipient's email at invite time.
func SendShareInvite(s Sender, to, inviterEmail, folderName, acceptURL string) error {
	folder := strings.TrimSpace(folderName)
	if folder == "" {
		folder = "a notebook"
	}
	body := fmt.Sprintf(`%s has invited you to collaborate on "%s" in Noplin.

Open Noplin to accept or decline the invitation:

%s
`, inviterEmail, folder, acceptURL)
	return s.Send(to, "You've been invited to a Noplin notebook", body)
}
