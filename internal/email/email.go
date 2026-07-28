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
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/smtp"
	"strings"
	"time"
)

// ErrDisabled is returned by a disabled sender's Send.
var ErrDisabled = errors.New("email: SMTP is not configured")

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
	cfg     Config
	timeout time.Duration
}

// NewSender returns an SMTPSender for cfg.
func NewSender(cfg Config) *SMTPSender {
	return &SMTPSender{cfg: cfg, timeout: 15 * time.Second}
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
			return fmt.Errorf("email: auth: %w", err)
		}
	}
	if err := client.Mail(s.cfg.From); err != nil {
		return fmt.Errorf("email: MAIL FROM: %w", err)
	}
	if err := client.Rcpt(to); err != nil {
		return fmt.Errorf("email: RCPT TO: %w", err)
	}
	wc, err := client.Data()
	if err != nil {
		return fmt.Errorf("email: DATA: %w", err)
	}
	if _, err := wc.Write(msg); err != nil {
		wc.Close()
		return fmt.Errorf("email: write body: %w", err)
	}
	if err := wc.Close(); err != nil {
		return fmt.Errorf("email: close body: %w", err)
	}
	return client.Quit()
}

// dial establishes an SMTP client per the configured TLS mode. Every branch
// puts an absolute deadline on the connection so the WHOLE conversation —
// not just connection establishment — is bounded: a tarpit or hung relay
// otherwise pins a goroutine and its TCP connection forever (the admin
// test-send abandons its goroutine after its own shorter timeout).
func (s *SMTPSender) dial(addr string) (*smtp.Client, error) {
	d := net.Dialer{Timeout: s.timeout}
	deadline := time.Now().Add(4 * s.timeout)
	switch strings.ToLower(s.cfg.TLSMode) {
	case "tls":
		conn, err := tls.DialWithDialer(&d, "tcp", addr, &tls.Config{ServerName: s.cfg.Host})
		if err != nil {
			return nil, fmt.Errorf("email: tls dial: %w", err)
		}
		_ = conn.SetDeadline(deadline)
		return smtp.NewClient(conn, s.cfg.Host)
	case "none":
		conn, err := d.Dial("tcp", addr)
		if err != nil {
			return nil, fmt.Errorf("email: dial: %w", err)
		}
		_ = conn.SetDeadline(deadline)
		return smtp.NewClient(conn, s.cfg.Host)
	default: // "starttls" (and empty)
		conn, err := d.Dial("tcp", addr)
		if err != nil {
			return nil, fmt.Errorf("email: dial: %w", err)
		}
		_ = conn.SetDeadline(deadline)
		client, err := smtp.NewClient(conn, s.cfg.Host)
		if err != nil {
			conn.Close()
			return nil, err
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
			return nil, fmt.Errorf("email: server %s does not offer STARTTLS; "+
				"set smtp.tls_mode to \"tls\" for implicit TLS, or to \"none\" to accept an unencrypted connection", s.cfg.Host)
		}
		if err := client.StartTLS(&tls.Config{ServerName: s.cfg.Host}); err != nil {
			client.Close()
			return nil, fmt.Errorf("email: starttls: %w", err)
		}
		return client, nil
	}
}

// buildMessage renders a minimal RFC 5322 message with CRLF line endings.
func buildMessage(from, to, subject, body string) []byte {
	var b strings.Builder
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
