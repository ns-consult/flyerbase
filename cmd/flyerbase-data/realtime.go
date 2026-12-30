package main

import (
	"net/http"
	"strings"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/hibernate"
	"github.com/ns-consult/flyerbase/internal/liveauth"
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
