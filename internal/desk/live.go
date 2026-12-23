package desk

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/dataapi"
)

// ListenPath is where a desk with a realtime gateway streams live feeds,
// under the desk's address: the gateway's own path, so Flyerbase's client
// SDKs listen to a feed at the desk as they would at the gateway.
const ListenPath = "/v1/listen"

// liveAt is where to listen to a problem's live feed, relative to the
// desk's address.
func liveAt(problemID string) string {
	return strings.TrimPrefix(ListenPath, "/") + "?" + url.Values{"doc": {"feeds/" + problemID}}.Encode()
}

// Listen serves the problems' live feeds at ListenPath, from the realtime
// gateway at RealtimeURL and in its protocol (docs/realtime.md), so that a
// screen needs no address but the desk's. It asks the gateway with the
// caller's own credentials, so the rules say who may listen, and passes on
// no other document and no query. Its streams end once closing is done, so
// they don't keep the desk from stopping: a client connects again, to
// another replica or the next one, and goes on where it was.
func (s *Server) Listen(closing context.Context) http.Handler {
	if s.RealtimeURL == nil {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			dataapi.WriteError(w, fmt.Errorf("%w: this desk has no live feed: its operator turns it on with -realtime", dataapi.ErrNotFound))
		})
	}
	gateway := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(s.RealtimeURL)
			r.Out.Header = http.Header{"Accept": {"text/event-stream"}}
			for _, k := range []string{"Authorization", caller.PayloadHeader, "Last-Event-ID"} {
				if v := r.In.Header.Get(k); v != "" {
					r.Out.Header.Set(k, v)
				}
			}
			q := url.Values{}
			for _, k := range []string{"doc", "resumeAfter"} {
				if v := r.In.URL.Query().Get(k); v != "" {
					q.Set(k, v)
				}
			}
			r.Out.URL.RawQuery = q.Encode()
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if r.Context().Err() == nil {
				slog.WarnContext(r.Context(), "live feed", "doc", r.URL.Query().Get("doc"), "err", err)
			}
			http.Error(w, "The live feed isn't answering. Try again in a moment.", http.StatusBadGateway)
		},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		problemID, ok := strings.CutPrefix(r.URL.Query().Get("doc"), "feeds/")
		if !ok || strings.Contains(problemID, "/") || r.URL.Query().Has("query") {
			dataapi.WriteError(w, fmt.Errorf("%w: the desk streams only a problem's live feed: doc=feeds/{problem}", dataapi.ErrBadInput))
			return
		}
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		defer context.AfterFunc(closing, cancel)()
		gateway.ServeHTTP(w, r.WithContext(ctx))
	})
}
