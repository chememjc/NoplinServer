package email

import (
	"bufio"
	"errors"
	"net"
	"net/textproto"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeSMTP is a minimal in-memory SMTP server speaking just enough of the
// protocol for SMTPSender (no TLS/auth) to deliver one message. It records the
// full DATA payload. Setting failCmd/failCode/failMsg makes it reject the
// first command matching that prefix with the given reply.
type fakeSMTP struct {
	ln       net.Listener
	mu       sync.Mutex
	data     string
	rcpt     string
	from     string
	failCmd  string
	failCode int
	failMsg  string
}

func startFakeSMTP(t *testing.T) *fakeSMTP {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeSMTP{ln: ln}
	go f.serve()
	t.Cleanup(func() { ln.Close() })
	return f
}

func (f *fakeSMTP) addr() string { return f.ln.Addr().String() }

func (f *fakeSMTP) serve() {
	conn, err := f.ln.Accept()
	if err != nil {
		return
	}
	defer conn.Close()
	br := bufio.NewReader(conn)
	write := func(s string) { conn.Write([]byte(s + "\r\n")) }

	write("220 fake ESMTP")
	inData := false
	var body strings.Builder
	for {
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		line, err := br.ReadString('\n')
		if err != nil {
			return
		}
		trimmed := strings.TrimRight(line, "\r\n")

		if inData {
			if trimmed == "." {
				inData = false
				f.mu.Lock()
				f.data = body.String()
				f.mu.Unlock()
				write("250 OK queued")
				continue
			}
			body.WriteString(trimmed + "\n")
			continue
		}

		if f.failCmd != "" && strings.HasPrefix(trimmed, f.failCmd) {
			write(strconv.Itoa(f.failCode) + " " + f.failMsg)
			continue
		}

		switch {
		case strings.HasPrefix(trimmed, "EHLO"), strings.HasPrefix(trimmed, "HELO"):
			write("250-fake")
			write("250-AUTH PLAIN")
			write("250 OK")
		case strings.HasPrefix(trimmed, "MAIL FROM:"):
			f.mu.Lock()
			f.from = trimmed
			f.mu.Unlock()
			write("250 OK")
		case strings.HasPrefix(trimmed, "RCPT TO:"):
			f.mu.Lock()
			f.rcpt = trimmed
			f.mu.Unlock()
			write("250 OK")
		case trimmed == "DATA":
			write("354 End data with <CR><LF>.<CR><LF>")
			inData = true
		case trimmed == "QUIT":
			write("221 Bye")
			return
		default:
			write("250 OK")
		}
	}
}

func TestSMTPSenderSend(t *testing.T) {
	f := startFakeSMTP(t)
	host, port, _ := net.SplitHostPort(f.addr())
	p, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}

	s := NewSender(Config{
		Enabled: true, Host: host, Port: p,
		From: "noreply@noplin.test", TLSMode: "none",
	})
	if err := s.Send("user@example.com", "Hello", "Line one\nLine two\n"); err != nil {
		t.Fatalf("send: %v", err)
	}

	// Give the goroutine a moment to record.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		f.mu.Lock()
		done := f.data != ""
		f.mu.Unlock()
		if done {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if !strings.Contains(f.rcpt, "user@example.com") {
		t.Fatalf("RCPT TO not recorded: %q", f.rcpt)
	}
	if !strings.Contains(f.from, "noreply@noplin.test") {
		t.Fatalf("MAIL FROM not recorded: %q", f.from)
	}
	if !strings.Contains(f.data, "Subject: Hello") {
		t.Fatalf("subject missing from body:\n%s", f.data)
	}
	if !strings.Contains(f.data, "Line one") || !strings.Contains(f.data, "Line two") {
		t.Fatalf("body not delivered:\n%s", f.data)
	}
	// Content filters (amavis in Docker Mailserver's default setup) BOUNCE
	// messages lacking these headers after SMTP already reported success —
	// mail then vanishes with no error anywhere on the sending side.
	if !strings.Contains(f.data, "Date: ") {
		t.Fatalf("Date header missing:\n%s", f.data)
	}
	if !strings.Contains(f.data, "Message-ID: <") || !strings.Contains(f.data, "@noplin.test>") {
		t.Fatalf("Message-ID header missing or not domained to the From address:\n%s", f.data)
	}
}

func TestDisabledSenderReturnsErrDisabled(t *testing.T) {
	s := NewSender(Config{Enabled: false})
	if err := s.Send("a@b.c", "s", "b"); err != ErrDisabled {
		t.Fatalf("disabled sender err = %v, want ErrDisabled", err)
	}
}

func TestSendPasswordResetUsesSender(t *testing.T) {
	var captured struct{ to, subject, body string }
	fake := senderFunc(func(to, subject, body string) error {
		captured.to, captured.subject, captured.body = to, subject, body
		return nil
	})
	if err := SendPasswordReset(fake, "user@example.com", "https://x/reset/abc", "Noplin"); err != nil {
		t.Fatal(err)
	}
	if captured.to != "user@example.com" {
		t.Fatalf("to = %q", captured.to)
	}
	if !strings.Contains(captured.body, "https://x/reset/abc") {
		t.Fatalf("reset link missing from body: %q", captured.body)
	}
}

// TestSendPasswordResetUsesAppName pins the branding wiring: a custom app
// name must appear in both the subject and the body, not just get accepted
// and silently ignored.
func TestSendPasswordResetUsesAppName(t *testing.T) {
	var captured struct{ subject, body string }
	fake := senderFunc(func(to, subject, body string) error {
		captured.subject, captured.body = subject, body
		return nil
	})
	if err := SendPasswordReset(fake, "user@example.com", "https://x/reset/abc", "LabNotes"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(captured.subject, "LabNotes") {
		t.Fatalf("subject missing app name: %q", captured.subject)
	}
	if !strings.Contains(captured.body, "LabNotes") {
		t.Fatalf("body missing app name: %q", captured.body)
	}
}

// senderFunc adapts a function to the Sender interface for tests.
type senderFunc func(to, subject, body string) error

func (f senderFunc) Send(to, subject, body string) error { return f(to, subject, body) }

// TestSendRejectsLineBreaksBeforeDial: a CR or LF smuggled into the recipient
// or subject would inject arbitrary headers into the RFC 5322 block, so Send
// must refuse it before ever opening a connection. The host here is an
// unroutable TEST-NET address: were the guard missing (or placed after the
// dial), the error would be a dial failure, not the line-break refusal.
func TestSendRejectsLineBreaksBeforeDial(t *testing.T) {
	s := NewSender(Config{
		Enabled: true, Host: "192.0.2.1", Port: 2525,
		From: "noreply@noplin.test", TLSMode: "none",
	})
	cases := []struct {
		name, to, subject string
	}{
		{"CRLF in recipient", "evil@x.y\r\nBcc: sneak@x.y", "hi"},
		{"LF in recipient", "evil@x.y\ninjected", "hi"},
		{"CR in subject", "ok@x.y", "hi\rX-Injected: 1"},
		{"CRLF in subject", "ok@x.y", "hi\r\nX-Injected: 1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := s.Send(tc.to, tc.subject, "body")
			if err == nil {
				t.Fatal("Send accepted a header-injecting value")
			}
			if !strings.Contains(err.Error(), "line break") {
				t.Fatalf("err = %v, want the line-break refusal", err)
			}
			if strings.Contains(err.Error(), "dial") {
				t.Fatalf("guard ran after dialing: %v", err)
			}
		})
	}
}

// TestNewDynamicResolvesConfigPerSend: the dynamic sender must re-evaluate
// its config closure on every Send, so a runtime settings change (disabled ->
// enabled) takes effect without rebuilding anything.
func TestNewDynamicResolvesConfigPerSend(t *testing.T) {
	f := startFakeSMTP(t)
	host, portStr, err := net.SplitHostPort(f.addr())
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	cur := Config{Enabled: false}
	s := NewDynamic(func() Config {
		mu.Lock()
		defer mu.Unlock()
		return cur
	})

	if err := s.Send("user@example.com", "Dyn subject", "dyn body"); err != ErrDisabled {
		t.Fatalf("disabled dynamic sender err = %v, want ErrDisabled", err)
	}

	mu.Lock()
	cur = Config{Enabled: true, Host: host, Port: port,
		From: "noreply@noplin.test", TLSMode: "none"}
	mu.Unlock()

	if err := s.Send("user@example.com", "Dyn subject", "dyn body"); err != nil {
		t.Fatalf("enabled dynamic sender: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		f.mu.Lock()
		done := f.data != ""
		f.mu.Unlock()
		if done {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !strings.Contains(f.data, "Subject: Dyn subject") || !strings.Contains(f.data, "dyn body") {
		t.Fatalf("flipped-on dynamic sender did not deliver:\n%s", f.data)
	}
}

// TestSendErrorStages pins that a server rejection at each conversation step
// surfaces as a SendError carrying that step's Stage and the server's
// textproto reply, so Diagnose can classify it.
func TestSendErrorStages(t *testing.T) {
	cases := []struct {
		name      string
		failCmd   string
		failCode  int
		wantStage Stage
		username  string
	}{
		{"auth rejected", "AUTH", 535, StageAuth, "user"},
		{"mail from rejected", "MAIL FROM:", 550, StageMailFrom, ""},
		{"rcpt rejected", "RCPT TO:", 550, StageRcptTo, ""},
		{"data rejected", "DATA", 554, StageData, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := startFakeSMTP(t)
			f.failCmd, f.failCode, f.failMsg = tc.failCmd, tc.failCode, "no"
			host, portStr, _ := net.SplitHostPort(f.addr())
			port, _ := strconv.Atoi(portStr)
			s := NewSender(Config{
				Enabled: true, Host: host, Port: port,
				Username: tc.username, Password: "pw",
				From: "noreply@noplin.test", TLSMode: "none",
			})
			err := s.Send("user@example.com", "s", "b")
			if err == nil {
				t.Fatal("Send succeeded despite server rejection")
			}
			var se *SendError
			if !errors.As(err, &se) {
				t.Fatalf("err = %v (%T), want *SendError", err, err)
			}
			if se.Stage != tc.wantStage {
				t.Fatalf("stage = %q, want %q", se.Stage, tc.wantStage)
			}
			var pe *textproto.Error
			if !errors.As(err, &pe) || pe.Code != tc.failCode {
				t.Fatalf("cause = %v, want textproto error %d", err, tc.failCode)
			}
		})
	}
}

// TestStartTLSNotOfferedFailsClosed: against a server with no STARTTLS the
// default mode must refuse to continue, with the sentinel and the TLS stage.
func TestStartTLSNotOfferedFailsClosed(t *testing.T) {
	f := startFakeSMTP(t)
	host, portStr, _ := net.SplitHostPort(f.addr())
	port, _ := strconv.Atoi(portStr)
	s := NewSender(Config{
		Enabled: true, Host: host, Port: port,
		From: "noreply@noplin.test", TLSMode: "starttls",
	})
	err := s.Send("user@example.com", "s", "b")
	if !errors.Is(err, ErrNoSTARTTLS) {
		t.Fatalf("err = %v, want ErrNoSTARTTLS", err)
	}
	var se *SendError
	if !errors.As(err, &se) || se.Stage != StageTLS {
		t.Fatalf("err = %v, want SendError at the tls stage", err)
	}
}
