package email

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/textproto"
	"os"
	"syscall"
)

// Diagnose turns a Send error into an actionable, human-readable explanation
// plus the raw error text for a technical-detail view. It classifies by the
// underlying cause first (DNS, refused, timeout, TLS, certificate) and falls
// back to the SMTP conversation stage carried by SendError.
func Diagnose(err error) (friendly, detail string) {
	if err == nil {
		return "", ""
	}
	detail = err.Error()

	if errors.Is(err, ErrDisabled) {
		return "SMTP is not configured or the Email (SMTP) feature is disabled.", detail
	}

	var stage Stage
	var se *SendError
	if errors.As(err, &se) {
		stage = se.Stage
	}

	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return fmt.Sprintf("The mail server could not be found — DNS lookup for %q failed. Check the SMTP server host.", dnsErr.Name), detail
	}
	if errors.Is(err, syscall.ECONNREFUSED) {
		return "Connection refused — nothing is listening at that host and port. Check the port and that the mail server is running.", detail
	}
	if errors.Is(err, syscall.EHOSTUNREACH) || errors.Is(err, syscall.ENETUNREACH) {
		return "The mail server is unreachable from this machine (network or routing problem).", detail
	}
	if errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) {
		return "The mail server closed the connection unexpectedly. A TLS mode mismatch is a common cause — STARTTLS is usually port 587, implicit TLS port 465.", detail
	}

	var netErr net.Error
	timedOut := errors.As(err, &netErr) && netErr.Timeout() || errors.Is(err, os.ErrDeadlineExceeded)
	if timedOut {
		if stage == StageDial || stage == StageTLS || stage == "" {
			return "Timed out connecting to the mail server — it may be down, the port may be wrong, or a firewall may be blocking it. A TLS mode mismatch (implicit TLS selected against a STARTTLS port, or vice versa) also stalls like this.", detail
		}
		return "The mail server stopped responding mid-conversation (timed out after connecting).", detail
	}

	var recordErr tls.RecordHeaderError
	if errors.As(err, &recordErr) {
		return "TLS handshake failed — the server did not answer with TLS. If it uses STARTTLS (typical on port 587), set TLS mode to STARTTLS; implicit TLS is usually port 465.", detail
	}
	var certErr *tls.CertificateVerificationError
	var unkAuth x509.UnknownAuthorityError
	var hostErr x509.HostnameError
	var invErr x509.CertificateInvalidError
	if errors.As(err, &certErr) || errors.As(err, &unkAuth) || errors.As(err, &hostErr) || errors.As(err, &invErr) {
		return "TLS certificate verification failed — the server's certificate is untrusted, expired, or does not match the host name.", detail
	}
	if errors.Is(err, ErrNoSTARTTLS) {
		return "The server does not offer STARTTLS on this port. Set TLS mode to Implicit TLS (usually port 465), or to None only for a trusted local relay.", detail
	}

	var protoErr *textproto.Error
	if errors.As(err, &protoErr) {
		code := fmt.Sprintf("%d %s", protoErr.Code, protoErr.Msg)
		switch {
		case stage == StageAuth:
			return "Authentication failed — the server rejected the username or password (" + code + ").", detail
		case stage == StageMailFrom && protoErr.Code >= 500:
			return "The From address was refused by the server (" + code + "). Many servers — including Docker Mailserver with spoof protection — require the From address to match the login user.", detail
		case stage == StageRcptTo && protoErr.Code >= 500:
			return "The recipient was refused by the server (" + code + ").", detail
		case protoErr.Code >= 400 && protoErr.Code < 500:
			return "The server temporarily refused the message (" + code + ") — often greylisting or rate limiting; try again in a few minutes.", detail
		}
	}

	if se != nil {
		return fmt.Sprintf("Sending failed at the %s step: %v", se.Stage, se.Err), detail
	}
	return "Sending failed: " + detail, detail
}
