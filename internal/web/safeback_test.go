package web

import "testing"

func TestSafeBack(t *testing.T) {
	const def = "/notebooks?sharing=1"
	cases := []struct {
		raw, want string
	}{
		{"/notes/abc?sharing=1", "/notes/abc?sharing=1"},
		{"/notes/abc?sharing=1#share", "/notes/abc?sharing=1#share"},
		{"/notebooks?virtual=published", "/notebooks?virtual=published"},
		{"", def},
		{"//evil.com", def},             // protocol-relative
		{"/\\evil.com", def},            // backslash variant some browsers normalize
		{"https://evil.com", def},       // absolute URL
		{"http://evil.com", def},        // absolute URL
		{"evil.com", def},               // no leading slash
		{"javascript:alert(1)", def},    // scheme, no leading slash
		{"/ok\r\nSet-Cookie: x=1", def}, // CRLF header injection
		{"/ok\nLocation: //evil", def},  // LF injection
		{"/ok\x00nul", def},             // NUL
		{"/ok\x7fdel", def},             // DEL control char
		{"/", "/"},                      // bare root is fine
	}
	for _, c := range cases {
		if got := safeBack(c.raw, def); got != c.want {
			t.Errorf("safeBack(%q) = %q, want %q", c.raw, got, c.want)
		}
	}
}
