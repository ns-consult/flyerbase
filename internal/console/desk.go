package console

import (
	"context"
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
	// Each address may call the desk's MCP endpoint and /allowed/ at deskRate,
	// and all callers together at deskAllRate.
	deskRate, deskBurst       = rate.Limit(2), 20
	deskAllRate, deskAllBurst = rate.Limit(50), 200
	// Each address may have deskStreams live feeds open, and all callers
	// together deskAllStreams: an open one costs memory here, at the desk
	// and at the realtime gateway, however little it says.
	deskStreams, deskAllStreams = 20, 500
	// deskAddresses caps how many addresses are remembered at once.
	deskAddresses = 10000
)

// deskHandler serves target's public paths, under a stripped /desk prefix:
// the pages, join.txt, /mcp, /allowed/ and the live feeds. Everything else, such as the
// desk's /metrics, is not found.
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
	limited := func(w http.ResponseWriter, r *http.Request) {
		if !limit.allow(r) {
			w.Header().Set("Retry-After", "1")
			http.Error(w, "Too many requests. Slow down and try again.", http.StatusTooManyRequests)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, deskBody)
		proxy.ServeHTTP(w, r)
	}
	mux.HandleFunc("/mcp", limited)
	// Where a sign-in waits that a person allowed at /allow/, for their agent.
	mux.HandleFunc("GET /allowed/{id}", limited)
	mux.HandleFunc("POST /allowed/{id}", limited)
	streams := &streamLimit{from: map[netip.Addr]int{}}
	mux.HandleFunc("GET /v1/listen", func(w http.ResponseWriter, r *http.Request) {
		// Any site may show what a guest sees of a feed, as flyer-base.com's
		// roadmap does. Never with credentials, and never /mcp.
		w.Header().Set("Access-Control-Allow-Origin", "*")
		leave, ok := streams.enter(r)
		if ok {
			defer leave()
			ok = limit.allow(r)
		}
		if !ok {
			w.Header().Set("Retry-After", "10")
			http.Error(w, "Too many live feeds are open. Try again in a moment.", http.StatusTooManyRequests)
			return
		}
		// It goes on for as long as a page is open: when the console stops,
		// the page connects again.
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		go func() {
			select {
			case <-s.Stopping:
				cancel()
			case <-ctx.Done():
			}
		}()
		proxy.ServeHTTP(w, r.WithContext(ctx))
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

// streamLimit limits open streams by client address, and in total.
type streamLimit struct {
	mu   sync.Mutex
	all  int
	from map[netip.Addr]int
}

// enter counts a stream in, unless too many are open. Call leave when it
// ends.
func (l *streamLimit) enter(r *http.Request) (leave func(), ok bool) {
	a, named := clientAddr(r)
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.all >= deskAllStreams || named && l.from[a] >= deskStreams {
		return nil, false
	}
	l.all++
	if named {
		l.from[a]++
	}
	return func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.all--
		if !named {
			return
		}
		if l.from[a]--; l.from[a] == 0 {
			delete(l.from, a)
		}
	}, true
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
