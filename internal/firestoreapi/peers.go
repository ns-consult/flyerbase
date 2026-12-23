package firestoreapi

import (
	"context"
	"encoding/hex"
	"maps"
	"net"
	"net/http"
	"net/http/httputil"
	"slices"
	"strings"
)

// A WebChannel session runs its Listen or Write stream on the replica that
// opened it, so with more than one replica the session id names that
// replica: {random}-{hex of its address}. Another replica that gets a
// request for the session forwards it there, but only to an address that
// Peers lists, so a made-up id can't send the service anywhere else.

// forwardedHeader marks a request one replica sent another, which is never
// forwarded again.
const forwardedHeader = "X-Flyerbase-Firestore-Forwarded"

// Peers lists the replicas' REST and WebChannel addresses (host:port).
type Peers func(ctx context.Context) ([]string, error)

// DNSPeers lists the addresses a DNS name resolves to, such as a headless
// Service's, each with port.
func DNSPeers(name, port string) Peers {
	return func(ctx context.Context) ([]string, error) {
		ips, err := net.DefaultResolver.LookupHost(ctx, name)
		if err != nil {
			return nil, err
		}
		out := make([]string, len(ips))
		for i, ip := range ips {
			out[i] = net.JoinHostPort(ip, port)
		}
		return out, nil
	}
}

// sessionID makes a session id for this replica.
func (wc *webChannel) sessionID(random string) string {
	if wc.self == "" {
		return random
	}
	return random + "-" + hex.EncodeToString([]byte(wc.self))
}

// owner is the replica a session id names, or "" for this one.
func (wc *webChannel) owner(sid string) string {
	_, h, ok := strings.Cut(sid, "-")
	if !ok || wc.self == "" {
		return ""
	}
	b, err := hex.DecodeString(h)
	if err != nil || string(b) == wc.self {
		return ""
	}
	return string(b)
}

// forward sends r to the replica that holds its session, and reports
// whether it did.
func (wc *webChannel) forward(w http.ResponseWriter, r *http.Request, sid string) bool {
	owner := wc.owner(sid)
	if owner == "" || wc.peers == nil || r.Header.Get(forwardedHeader) != "" {
		return false
	}
	peers, err := wc.peers(r.Context())
	if err != nil || !slices.Contains(peers, owner) {
		return false
	}
	own := w.Header().Clone()
	p := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme, pr.Out.URL.Host = "http", owner
			pr.Out.Host = r.Host
			pr.Out.Header.Set(forwardedHeader, "1")
		},
		// Back channel chunks go out as they come.
		FlushInterval: -1,
		// An owner that is gone (killed, rescheduled) took the session with
		// it: say so as for any session this replica doesn't know, and the
		// SDK opens a new one, here or on another replica.
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			// The browser reads the answer only with this replica's CORS
			// headers, which were set aside for the owner's.
			maps.Copy(w.Header(), own)
			http.Error(w, "Unknown SID", http.StatusBadRequest)
		},
	}
	// The owner sets the CORS headers; two of each would be refused.
	for k := range w.Header() {
		w.Header().Del(k)
	}
	p.ServeHTTP(w, r)
	return true
}
