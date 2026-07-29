// Package email sends transactional mail (password resets, share
// invitations) over SMTP. It is a small, dependency-light client built on
// net/smtp supporting the three common transport modes: implicit TLS
// ("tls", usually port 465), opportunistic STARTTLS ("starttls", usually port
// 587) and cleartext ("none", for a trusted local relay).
//
// All features are gated by Config.Enabled at the call site; a disabled
// configuration yields a Sender whose Send returns ErrDisabled.
package email

import (
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/smtp"
	"strings"
	"time"
)

// ErrDisabled is returned by a disabled sender's Send.
var ErrDisabled = errors.New("email: SMTP is not configured")

// ErrNoSTARTTLS is returned when tls_mode is "starttls" but the server does
// not offer the STARTTLS extension (see the fail-closed rationale in dial).
var ErrNoSTARTTLS = errors.New("server does not offer STARTTLS; " +
	"set smtp.tls_mode to \"tls\" for implicit TLS, or to \"none\" to accept an unencrypted connection")

// Stage identifies which step of the SMTP conversation a send failed at.
type Stage string

const (
	StageDial     Stage = "dial"      // TCP connect, DNS, server greeting
	StageTLS      Stage = "tls"       // implicit-TLS or STARTTLS handshake
	StageAuth     Stage = "auth"      // AUTH
	StageMailFrom Stage = "mail from" // MAIL FROM
	StageRcptTo   Stage = "rcpt to"   // RCPT TO
	StageData     Stage = "data"      // DATA, body write, close, QUIT
)

// SendError wraps a send failure with the conversation stage it occurred at,
// so callers can turn raw transport errors into actionable diagnostics (see
// Diagnose).
type SendError struct {
	Stage Stage
	Err   error
}

func (e *SendError) Error() string { return "email: " + string(e.Stage) + ": " + e.Err.Error() }
func (e *SendError) Unwrap() error { return e.Err }

func sendErr(stage Stage, err error) error { return &SendError{Stage: stage, Err: err} }

// Conversation time bounds. The sum of a worst-case send (dial + handshake +
// whole SMTP exchange, ~18s) is deliberately kept under the admin test
// page's 20s verdict budget (web smtpTestTimeout) so a slow failure reports
// its real cause instead of a generic timeout.
const (
	dialTimeout         = 8 * time.Second  // TCP connect (+ TLS handshake for implicit TLS)
	conversationTimeout = 10 * time.Second // absolute deadline after the connection is up
)

// Config is the [smtp] section.
type Config struct {
	Enabled  bool   `toml:"enabled"`
	Host     string `toml:"host"`
	Port     int    `toml:"port"`
	Username string `toml:"username"`
	Password string `toml:"password"`
	From     string `toml:"from"`
	// TLSMode is "starttls" (default), "tls" (implicit) or "none".
	TLSMode string `toml:"tls_mode"`
}

// Sender delivers a single plaintext message. It is an interface so callers
// (and tests) can inject alternatives.
type Sender interface {
	Send(to, subject, body string) error
}

// SMTPSender is the production net/smtp implementation.
type SMTPSender struct {
	cfg Config
}

// NewSender returns an SMTPSender for cfg.
func NewSender(cfg Config) *SMTPSender {
	return &SMTPSender{cfg: cfg}
}

// dynamicSender re-resolves its configuration on every send, so settings
// changed at runtime (the admin SMTP page) take effect immediately without
// rebuilding anything.
type dynamicSender struct {
	cfg func() Config
}

// NewDynamic returns a Sender whose configuration is produced by cfg at each
// Send. cfg must be safe for concurrent use.
func NewDynamic(cfg func() Config) Sender {
	return dynamicSender{cfg: cfg}
}

func (d dynamicSender) Send(to, subject, body string) error {
	return NewSender(d.cfg()).Send(to, subject, body)
}

// Enabled reports whether the sender is configured to send.
func (s *SMTPSender) Enabled() bool { return s.cfg.Enabled }

// Send delivers a UTF-8 plaintext message to a single recipient.
func (s *SMTPSender) Send(to, subject, body string) error {
	if !s.cfg.Enabled {
		return ErrDisabled
	}
	// buildMessage interpolates from/to/subject into the RFC 5322 header
	// block; a CR/LF smuggled through any of them (a crafted recipient
	// field, a hand-edited config From) would inject arbitrary headers or
	// messages. Reject outright.
	if strings.ContainsAny(to, "\r\n") || strings.ContainsAny(subject, "\r\n") ||
		strings.ContainsAny(s.cfg.From, "\r\n") {
		return fmt.Errorf("email: from, recipient or subject contains a line break")
	}
	addr := net.JoinHostPort(s.cfg.Host, fmt.Sprintf("%d", s.cfg.Port))
	msg := buildMessage(s.cfg.From, to, subject, body)

	client, err := s.dial(addr)
	if err != nil {
		return err
	}
	defer client.Close()

	if s.cfg.Username != "" {
		auth := smtp.PlainAuth("", s.cfg.Username, s.cfg.Password, s.cfg.Host)
		if err := client.Auth(auth); err != nil {
			return sendErr(StageAuth, err)
		}
	}
	if err := client.Mail(s.cfg.From); err != nil {
		return sendErr(StageMailFrom, err)
	}
	if err := client.Rcpt(to); err != nil {
		return sendErr(StageRcptTo, err)
	}
	wc, err := client.Data()
	if err != nil {
		return sendErr(StageData, err)
	}
	if _, err := wc.Write(msg); err != nil {
		wc.Close()
		return sendErr(StageData, err)
	}
	if err := wc.Close(); err != nil {
		return sendErr(StageData, err)
	}
	if err := client.Quit(); err != nil {
		return sendErr(StageData, err)
	}
	return nil
}

// dial establishes an SMTP client per the configured TLS mode. Every branch
// puts an absolute deadline on the connection so the WHOLE conversation —
// not just connection establishment — is bounded: a tarpit or hung relay
// otherwise pins a goroutine and its TCP connection forever.
func (s *SMTPSender) dial(addr string) (*smtp.Client, error) {
	d := net.Dialer{Timeout: dialTimeout}
	deadline := time.Now().Add(conversationTimeout)
	switch strings.ToLower(s.cfg.TLSMode) {
	case "tls":
		conn, err := tls.DialWithDialer(&d, "tcp", addr, &tls.Config{ServerName: s.cfg.Host})
		if err != nil {
			return nil, sendErr(StageTLS, err)
		}
		_ = conn.SetDeadline(deadline)
		client, err := smtp.NewClient(conn, s.cfg.Host)
		if err != nil {
			conn.Close()
			return nil, sendErr(StageDial, err)
		}
		return client, nil
	case "none":
		conn, err := d.Dial("tcp", addr)
		if err != nil {
			return nil, sendErr(StageDial, err)
		}
		_ = conn.SetDeadline(deadline)
		client, err := smtp.NewClient(conn, s.cfg.Host)
		if err != nil {
			conn.Close()
			return nil, sendErr(StageDial, err)
		}
		return client, nil
	default: // "starttls" (and empty)
		conn, err := d.Dial("tcp", addr)
		if err != nil {
			return nil, sendErr(StageDial, err)
		}
		_ = conn.SetDeadline(deadline)
		client, err := smtp.NewClient(conn, s.cfg.Host)
		if err != nil {
			conn.Close()
			return nil, sendErr(StageDial, err)
		}
		// Fail closed when the peer does not offer STARTTLS.
		//
		// Continuing in cleartext here would be a silent downgrade an on-path
		// attacker can force simply by stripping "250-STARTTLS" from the EHLO
		// response. What then goes over the wire in the clear is, among other
		// things, the password-reset link — a single-use but complete
		// account-takeover credential. An operator who genuinely needs a
		// plaintext hop has to say so with tls_mode = "none".
		if ok, _ := client.Extension("STARTTLS"); !ok {
			client.Close()
			return nil, sendErr(StageTLS, fmt.Errorf("server %s: %w", s.cfg.Host, ErrNoSTARTTLS))
		}
		if err := client.StartTLS(&tls.Config{ServerName: s.cfg.Host}); err != nil {
			client.Close()
			return nil, sendErr(StageTLS, err)
		}
		return client, nil
	}
}

// buildMessage renders a minimal RFC 5322 message with CRLF line endings.
// Date and Message-ID are required/expected by content filters — amavis
// (Docker Mailserver's default) silently BOUNCES messages without a Date
// header after the SMTP transaction has already reported success.
func buildMessage(from, to, subject, body string) []byte {
	var b strings.Builder
	b.WriteString("Date: " + time.Now().Format(time.RFC1123Z) + "\r\n")
	b.WriteString("Message-ID: <" + messageID(from) + ">\r\n")
	b.WriteString("From: " + from + "\r\n")
	b.WriteString("To: " + to + "\r\n")
	b.WriteString("Subject: " + subject + "\r\n")
	b.WriteString("MIME-Version: 1.0\r\n")
	b.WriteString("Content-Type: text/plain; charset=utf-8\r\n")
	b.WriteString("\r\n")
	// Normalize the body to CRLF.
	body = strings.ReplaceAll(body, "\r\n", "\n")
	b.WriteString(strings.ReplaceAll(body, "\n", "\r\n"))
	return []byte(b.String())
}

// messageID builds a unique RFC 5322 Message-ID, domained to the From
// address so it is plausible to spam filters.
func messageID(from string) string {
	var rnd [16]byte
	_, _ = rand.Read(rnd[:])
	domain := "noplin.local"
	if i := strings.LastIndexByte(from, '@'); i >= 0 && i < len(from)-1 {
		domain = from[i+1:]
	}
	return hex.EncodeToString(rnd[:]) + "@" + domain
}
