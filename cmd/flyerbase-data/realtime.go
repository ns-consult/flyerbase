package main

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/hibernate"
	"github.com/ns-consult/flyerbase/internal/liveauth"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/query"
	"github.com/ns-consult/flyerbase/internal/realtime"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/telemetry"
)

// realtimeOptions are the -realtime flags, as flyerbase-realtime takes them.
type realtimeOptions struct {
	heartbeat, maxDuration time.Duration
	origins                string
	maxTargets, buffer     int
	maxDocuments           int
}

// realtimeGateway is the gateway flyerbase-data serves with -realtime:
// flyerbase-realtime's, on this process's API. Listeners take whatever
// query they are given, as there (indexes only matter for the one-page
// snapshot), so they get a copy of the API that allows unindexed queries.
func realtimeGateway(api *dataapi.API, js jetstream.JetStream, scope subject.Scope, users *liveauth.Watcher, o realtimeOptions) *realtime.Gateway {
	listen := *api
	listen.AllowUnindexed = true
	gw := &realtime.Gateway{API: &listen, JS: js, Scope: scope, Heartbeat: o.heartbeat, MaxDuration: o.maxDuration,
		MaxTargets: o.maxTargets, Buffer: o.buffer, MaxDocuments: o.maxDocuments}
	if users != nil {
		gw.Users = users
	}
	if o.origins != "" {
		gw.OriginPatterns = strings.Split(o.origins, ",")
	}
	return gw
}

// realtimeHandler is the gateway's handler, which stamps activity like
// the Data API does, so listeners keep a hibernating database awake.
func realtimeHandler(gw *realtime.Gateway, activity any) http.Handler {
	h := gw.Handler()
	if t, ok := activity.(*hibernate.Tracker); ok {
		h = hibernate.Middleware(t, h)
	}
	return h
}

// routes are the APIs beside the documents.
type routes []interface{ Register(mux *http.ServeMux) }

// dataMux is everything flyerbase-data serves: task queues and topics, the
// Data API, metrics, and with gw the realtime listeners beside them.
// indexesNow answers with the index file that this replica has read, and how far its
// indexes are. Like the metrics, it is for the cluster: no route leads to it.
func indexesNow(file func() *query.IndexConfig, store *projection.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		out := projection.IndexesNow{Revision: file().Revision}
		gen, err := store.Live(r.Context())
		if err == nil {
			out.Indexes, err = store.IndexStates(r.Context(), gen)
		}
		if err != nil {
			slog.WarnContext(r.Context(), "indexes", "err", err)
			http.Error(w, "the projection doesn't answer", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	}
}

func dataMux(api *dataapi.API, enqueue routes, gw *realtime.Gateway) *http.ServeMux {
	mux := http.NewServeMux()
	for _, r := range enqueue {
		r.Register(mux)
	}
	mux.Handle("/", api.Handler())
	mux.Handle("GET /metrics", telemetry.MetricsHandler())
	if gw != nil {
		h := otelhttp.NewHandler(realtimeHandler(gw, api.Activity), "realtime")
		mux.Handle("GET /v1/listen", h)
		mux.Handle("GET /v1/connect", h)
	}
	return mux
}
