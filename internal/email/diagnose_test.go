package email

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/textproto"
	"os"
	"strings"
	"syscall"
	"testing"
)

// timeoutErr is a synthetic net.Error whose Timeout() is true.
type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

func TestDiagnose(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string // substring of the friendly message
	}{
		{"nil", nil, ""},
		{"disabled", ErrDisabled, "not configured"},
		{"dns", &SendError{StageDial, &net.DNSError{IsNotFound: true, Name: "smtp.nowhere.test"}},
			"could not be found"},
		{"refused", &SendError{StageDial, &net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}},
			"Connection refused"},
		{"unreachable", &SendError{StageDial, &net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.EHOSTUNREACH)}},
			"unreachable"},
		{"reset", &SendError{StageData, &net.OpError{Op: "write", Err: os.NewSyscallError("write", syscall.ECONNRESET)}},
			"closed the connection"},
		{"dial timeout", &SendError{StageDial, timeoutErr{}}, "Timed out connecting"},
		{"mid-conversation timeout", &SendError{StageAuth, timeoutErr{}}, "stopped responding"},
		{"plaintext against tls port", &SendError{StageTLS, tls.RecordHeaderError{Msg: "first record does not look like a TLS handshake"}},
			"did not answer with TLS"},
		{"bad cert", &SendError{StageTLS, x509.UnknownAuthorityError{}}, "certificate verification failed"},
		{"no starttls", &SendError{StageTLS, ErrNoSTARTTLS}, "does not offer STARTTLS"},
		{"auth rejected", &SendError{StageAuth, &textproto.Error{Code: 535, Msg: "5.7.8 authentication failed"}},
			"Authentication failed"},
		{"from rejected", &SendError{StageMailFrom, &textproto.Error{Code: 550, Msg: "5.7.1 sender mismatch"}},
			"From address was refused"},
		{"rcpt rejected", &SendError{StageRcptTo, &textproto.Error{Code: 550, Msg: "5.1.1 no such user"}},
			"recipient was refused"},
		{"greylisted", &SendError{StageRcptTo, &textproto.Error{Code: 451, Msg: "4.7.1 try again later"}},
			"temporarily refused"},
		{"fallback with stage", &SendError{StageData, errors.New("weird")}, "data step"},
		{"fallback bare", errors.New("weird"), "Sending failed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			friendly, detail := Diagnose(tc.err)
			if tc.err == nil {
				if friendly != "" || detail != "" {
					t.Fatalf("Diagnose(nil) = %q, %q", friendly, detail)
				}
				return
			}
			if !strings.Contains(friendly, tc.want) {
				t.Fatalf("friendly = %q, want substring %q", friendly, tc.want)
			}
			if detail != tc.err.Error() {
				t.Fatalf("detail = %q, want raw error %q", detail, tc.err.Error())
			}
		})
	}
}
