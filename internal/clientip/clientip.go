// Package clientip resolves the real client IP of an HTTP request while
// honoring only trusted reverse proxies.
//
// The X-Real-IP and X-Forwarded-For headers are trivially spoofable by a
// direct client, so they are honored only when the immediate peer
// (r.RemoteAddr) is a configured trusted proxy. With no trusted proxies
// configured — the secure default — the peer address is used verbatim and the
// forwarding headers are ignored. This is shared by the API and web rate
// limiters and the audit log so IP attribution is consistent.
package clientip

import (
	"net"
	"net/http"
	"strings"
)

// Trust captures the trusted-proxy policy. The zero value trusts no proxy
// (headers ignored).
type Trust struct {
	nets  []*net.IPNet
	count int // number of trusted proxies in front (operator asserted)
}

// NewTrust builds a Trust from a list of CIDRs and an optional trusted-proxy
// count. Either or both may be empty/zero.
func NewTrust(cidrs []string, count int) (Trust, error) {
	t := Trust{count: count}
	for _, c := range cidrs {
		_, n, err := net.ParseCIDR(strings.TrimSpace(c))
		if err != nil {
			return Trust{}, err
		}
		t.nets = append(t.nets, n)
	}
	return t, nil
}

// hostOf strips the port from a host:port RemoteAddr, tolerating a bare host.
func hostOf(remoteAddr string) string {
	if h, _, err := net.SplitHostPort(remoteAddr); err == nil {
		return h
	}
	return remoteAddr
}

// trusts reports whether ip is a trusted proxy.
//
// A CIDR list, when present, is always authoritative: a proxy count says how
// many hops to skip, not that peer identity stops mattering. Only when no
// CIDRs are configured does a positive count fall back to trusting any peer —
// which is safe solely if the listener is unreachable except through the
// proxy, and which Config.Validate refuses in production.
func (t Trust) trusts(ip string) bool {
	if t.count > 0 && len(t.nets) == 0 {
		return true
	}
	parsed := net.ParseIP(strings.TrimSpace(ip))
	if parsed == nil {
		return false
	}
	for _, n := range t.nets {
		if n.Contains(parsed) {
			return true
		}
	}
	return false
}

// From returns the client IP for r. When the direct peer is not a trusted
// proxy, the peer address is returned and forwarding headers are ignored.
//
// The result is always a syntactically valid IP: forwarding headers are
// attacker-controlled even on a trusted hop (the proxy appends, it does not
// sanitize what came before), and an unvalidated value flows into rate-limiter
// keys and the audit log. A header entry that does not parse falls back to the
// peer address rather than becoming an arbitrary-length attacker-chosen
// string.
func (t Trust) From(r *http.Request) string {
	peer := hostOf(r.RemoteAddr)
	got := t.resolve(r, peer)
	if net.ParseIP(strings.TrimSpace(got)) == nil {
		return peer
	}
	return got
}

func (t Trust) resolve(r *http.Request, peer string) string {
	if !t.trusts(peer) {
		return peer
	}
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		var parts []string
		for _, p := range strings.Split(xff, ",") {
			if p = strings.TrimSpace(p); p != "" {
				parts = append(parts, p)
			}
		}
		if len(parts) == 0 {
			// fall through to X-Real-IP / peer
		} else if t.count > 0 {
			// The client sits `count` hops back from the rightmost entry.
			if idx := len(parts) - t.count; idx >= 0 && idx < len(parts) {
				return parts[idx]
			}
			return parts[0]
		} else {
			// Walk right-to-left, returning the first entry that is not itself
			// a trusted proxy.
			for i := len(parts) - 1; i >= 0; i-- {
				if !t.trusts(parts[i]) {
					return parts[i]
				}
			}
			return parts[0]
		}
	}
	if ip := strings.TrimSpace(r.Header.Get("X-Real-IP")); ip != "" {
		return ip
	}
	return peer
}
