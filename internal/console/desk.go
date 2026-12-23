package console

import (
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/ns-consult/flyerbase/internal/deskui"
)

// The shared problems desk (docs/problems.md) at /desk/, on the console's
// own host: a DomainMapping sends a whole host to one Service, so the
// console passes the desk's paths on. It adds no authority. The desk
// verifies each caller's own token, and the console's session cookie stays
// here.
const (
	// deskBody is the largest request body passed on to the desk.
	deskBody = 4 << 20
	// Each address may call the desk's MCP endpoint at deskRate, and all
	// callers together at deskAllRate.
	deskRate, deskBurst       = rate.Limit(2), 20
	deskAllRate, deskAllBurst = rate.Limit(50), 200
	// deskAddresses caps how many addresses are remembered at once.
	deskAddresses = 10000
)

// deskHandler serves target's public paths, under a stripped /desk prefix:
// the pages, join.txt and /mcp. Everything else, such as the desk's
// /metrics, is not found.
func (s *Server) deskHandler(target *url.URL) http.Handler {
	proxy := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(target)
			for _, h := range []string{"Cookie", "X-Jwt-Payload"} {
				r.Out.Header.Del(h)
			}
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			slog.Warn("desk", "path", r.URL.Path, "err", err)
			http.Error(w, "The desk is not answering. Try again in a moment.", http.StatusBadGateway)
		},
	}
	limit := &callerLimit{now: s.now, all: rate.NewLimiter(deskAllRate, deskAllBurst)}
	mux := http.NewServeMux()
	for _, p := range deskui.Paths {
		mux.Handle("GET "+p, proxy)
		mux.Handle("GET "+strings.TrimSuffix(p, "/"), proxy) // the desk redirects to the page
	}
	mux.Handle("GET /join.txt", proxy)
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		if !limit.allow(r) {
			w.Header().Set("Retry-After", "1")
			http.Error(w, "Too many requests. Slow down and try again.", http.StatusTooManyRequests)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, deskBody)
		proxy.ServeHTTP(w, r)
	})
	mux.Handle("GET /{$}", http.RedirectHandler("/desk/problems/", http.StatusFound))
	return http.StripPrefix("/desk", mux)
}

// callerLimit limits requests by client address, and in total.
type callerLimit struct {
	now  func() time.Time
	all  *rate.Limiter
	mu   sync.Mutex
	from map[netip.Addr]*rate.Limiter
}

func (l *callerLimit) allow(r *http.Request) bool {
	now := l.now()
	if a, ok := clientAddr(r); ok && !l.of(a, now).AllowN(now, 1) {
		return false
	}
	return l.all.AllowN(now, 1)
}

func (l *callerLimit) of(a netip.Addr, now time.Time) *rate.Limiter {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.from) >= deskAddresses {
		for k, v := range l.from { // forget who is idle: a full bucket is a new one
			if v.TokensAt(now) >= deskBurst {
				delete(l.from, k)
			}
		}
		if len(l.from) >= deskAddresses {
			l.from = nil
		}
	}
	if l.from == nil {
		l.from = map[netip.Addr]*rate.Limiter{}
	}
	lim := l.from[a]
	if lim == nil {
		lim = rate.NewLimiter(deskRate, deskBurst)
		l.from[a] = lim
	}
	return lim
}

// clientAddr is the caller's public address: the last one in
// X-Forwarded-For, which the ingress in front adds, since anything before
// it is the caller's own claim. A private address is a node or proxy that
// many callers share, so it names nobody, and only the total limit applies.
// An IPv6 caller counts as its /64.
func clientAddr(r *http.Request) (netip.Addr, bool) {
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
	if a.Is6() {
		p, _ := a.Prefix(64)
		a = p.Addr()
	}
	return a, true
}
