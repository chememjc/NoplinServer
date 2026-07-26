package clientip

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func req(remote, xff, xrealip string) *http.Request {
	r := &http.Request{RemoteAddr: remote, Header: http.Header{}}
	if xff != "" {
		r.Header.Set("X-Forwarded-For", xff)
	}
	if xrealip != "" {
		r.Header.Set("X-Real-IP", xrealip)
	}
	return r
}

func TestUntrustedPeerIgnoresHeaders(t *testing.T) {
	// No trusted proxies configured: spoofed headers from a direct peer are
	// ignored; the RemoteAddr host is used (H1).
	tr, err := NewTrust(nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := tr.From(req("203.0.113.9:5555", "1.2.3.4", "9.9.9.9"))
	if got != "203.0.113.9" {
		t.Fatalf("untrusted peer must use RemoteAddr, got %q", got)
	}
}

func TestTrustedProxyHonorsXFF(t *testing.T) {
	// The direct peer is a trusted proxy, so the real client is taken from the
	// forwarding header.
	tr, err := NewTrust([]string{"10.0.0.0/8"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := tr.From(req("10.1.2.3:443", "198.51.100.7, 10.1.2.3", ""))
	if got != "198.51.100.7" {
		t.Fatalf("trusted proxy should surface the client XFF, got %q", got)
	}
	// X-Real-IP honored when no XFF present.
	got = tr.From(req("10.1.2.3:443", "", "198.51.100.8"))
	if got != "198.51.100.8" {
		t.Fatalf("trusted proxy should honor X-Real-IP, got %q", got)
	}
}

func TestSpoofedXRealIPFromUntrustedPeerIgnored(t *testing.T) {
	tr, _ := NewTrust([]string{"10.0.0.0/8"}, 0)
	// Peer is NOT in the trusted range: its X-Real-IP is a spoof and ignored.
	got := tr.From(req("203.0.113.44:1000", "", "10.0.0.1"))
	if got != "203.0.113.44" {
		t.Fatalf("spoofed X-Real-IP from untrusted peer must be ignored, got %q", got)
	}
}

func TestProxyCount(t *testing.T) {
	// One trusted proxy in front: it appends the client's address to XFF, so the
	// single XFF entry is the client (RemoteAddr is the proxy).
	tr, _ := NewTrust(nil, 1)
	if got := tr.From(req("172.16.0.1:80", "198.51.100.5", "")); got != "198.51.100.5" {
		t.Fatalf("proxy_count=1 should pick the client, got %q", got)
	}
	// Two trusted proxies: XFF is [client, proxy1] (proxy2 is RemoteAddr); the
	// client is `count` entries back from the right.
	tr2, _ := NewTrust(nil, 2)
	if got := tr2.From(req("10.0.0.2:80", "198.51.100.5, 10.0.0.9", "")); got != "198.51.100.5" {
		t.Fatalf("proxy_count=2 should pick the client, got %q", got)
	}
}

func TestCIDRListStaysAuthoritativeWithProxyCount(t *testing.T) {
	// A count says how many hops to skip; it must not disable peer checking
	// when the operator has also named the proxies.
	tr, err := NewTrust([]string{"10.0.0.0/8"}, 1)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "203.0.113.9:1234"
	r.Header.Set("X-Forwarded-For", "1.2.3.4")
	if got := tr.From(r); got != "203.0.113.9" {
		t.Fatalf("untrusted peer with a CIDR list: got %q, want the peer address", got)
	}

	// The named proxy is still honored.
	r.RemoteAddr = "10.1.2.3:1234"
	if got := tr.From(r); got != "1.2.3.4" {
		t.Fatalf("trusted peer: got %q, want the forwarded address", got)
	}
}

func TestForwardedValueMustParseAsIP(t *testing.T) {
	tr, err := NewTrust([]string{"127.0.0.0/8"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "127.0.0.1:5000"

	// A garbage header must not become a rate-limiter key or an audit-log
	// entry; it falls back to the peer.
	for _, bad := range []string{"not-an-ip", strings.Repeat("A", 4096), "1.2.3.4/24", ""} {
		r.Header.Set("X-Forwarded-For", bad)
		if got := tr.From(r); got != "127.0.0.1" {
			t.Fatalf("XFF %q: got %q, want the peer address", bad, got)
		}
	}
	r.Header.Del("X-Forwarded-For")
	r.Header.Set("X-Real-IP", "junk")
	if got := tr.From(r); got != "127.0.0.1" {
		t.Fatalf("bad X-Real-IP: got %q, want the peer address", got)
	}
}
