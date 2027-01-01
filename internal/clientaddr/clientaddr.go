// Package clientaddr finds out which address a request comes from.
package clientaddr

import (
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// Of is the caller's public address: the last one in X-Forwarded-For, which
// the ingress in front adds, since anything before it is the caller's own
// claim. A private address is a node or proxy that many callers share, so it
// names nobody, and Of reports false. An IPv6 caller counts as its /64.
func Of(r *http.Request) (netip.Addr, bool) {
	a, ok := Exact(r)
	if ok && a.Is6() {
		p, _ := a.Prefix(64)
		a = p.Addr()
	}
	return a, ok
}

// Exact is Of with the whole of an IPv6 address.
func Exact(r *http.Request) (netip.Addr, bool) {
	raw := r.RemoteAddr
	if h, _, err := net.SplitHostPort(raw); err == nil {
		raw = h
	}
	if xff := r.Header.Values("X-Forwarded-For"); len(xff) > 0 {
		parts := strings.Split(xff[len(xff)-1], ",")
		raw = strings.TrimSpace(parts[len(parts)-1])
	}
	a, err := netip.ParseAddr(raw)
	if err != nil {
		return a, false
	}
	a = a.Unmap().WithZone("")
	if a.IsPrivate() || a.IsLoopback() || a.IsLinkLocalUnicast() {
		return a, false
	}
	return a, true
}
