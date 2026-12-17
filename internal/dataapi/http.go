package dataapi

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/telemetry"
)

// PayloadHeader carries the verified token claims from the gateway, as
// base64url JSON. Envoy Gateway's JWT filter forwards them this way; the
// Data API is never exposed without the gateway in front.
const PayloadHeader = "X-Jwt-Payload"

// Claims are the token claims the Data API understands.
type Claims struct {
	Sub         string   `json:"sub"`
	Anonymous   bool     `json:"anonymous,omitempty"`
	Roles       []string `json:"roles,omitempty"`
	AgentRev    string   `json:"agent_revision,omitempty"`
	ActOnBehalf string   `json:"obo,omitempty"`
	Kind        string   `json:"kind,omitempty"` // "user" (default), "agent" or "workload"
}

// PrincipalFrom reads the caller from the gateway's header. No header means
// an unauthenticated caller.
func PrincipalFrom(r *http.Request) (Principal, error) {
	h := r.Header.Get(PayloadHeader)
	if h == "" {
		return Principal{AuthType: event.AuthUnauthenticated}, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(h, "="))
	if err != nil {
		return Principal{}, ErrBadInput
	}
	var c Claims
	if err := json.Unmarshal(raw, &c); err != nil || c.Sub == "" {
		return Principal{}, ErrBadInput
	}
	p := Principal{ID: c.Sub, Roles: c.Roles}
	switch {
	case c.Kind == "agent":
		p.AuthType, p.OnBehalfOf, p.AgentRev = event.AuthAgent, c.ActOnBehalf, c.AgentRev
	case c.Kind == "workload":
		p.AuthType = event.AuthWorkload
	case c.Anonymous:
		p.AuthType = event.AuthAnonymous
	default:
		p.AuthType = event.AuthUser
	}
	return p, nil
}

// Handler serves the API under /v1/documents/{path...}.
//
//	GET    /v1/documents/{path}?minVersion=N   read
//	POST   /v1/documents/{collection}/{id}     create (fails if it exists)
//	PUT    /v1/documents/{path}                set (If-Match: version optional)
//	PATCH  /v1/documents/{path}?updateMask=a,b update fields
//	DELETE /v1/documents/{path}                delete
func (a *API) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/documents/", a.serve)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.Handle("GET /metrics", telemetry.MetricsHandler())
	return otelhttp.NewHandler(mux, "dataapi")
}

func (a *API) serve(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	docPath := strings.TrimPrefix(r.URL.Path, "/v1/documents/")
	p, err := PrincipalFrom(r)
	if err != nil {
		fail(w, err)
		return
	}
	tp := r.Header.Get("Traceparent")
	ifVersion, err := ParseVersion(r.Header.Get("If-Match"))
	if err != nil {
		fail(w, err)
		return
	}

	switch r.Method {
	case http.MethodGet:
		var minV uint64
		if s := r.URL.Query().Get("minVersion"); s != "" {
			if minV, err = strconv.ParseUint(s, 10, 64); err != nil {
				fail(w, ErrBadInput)
				return
			}
		}
		d, err := a.Get(ctx, p, docPath, minV)
		if err != nil {
			fail(w, err)
			return
		}
		w.Header().Set("ETag", strconv.Quote(strconv.FormatUint(d.Version, 10)))
		reply(w, http.StatusOK, d)
		return
	case http.MethodDelete:
		res, err := a.Delete(ctx, p, docPath, ifVersion, tp)
		writeResult(w, http.StatusOK, res, err)
		return
	}

	var body map[string]any
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
		fail(w, ErrBadInput)
		return
	}
	switch r.Method {
	case http.MethodPost:
		res, err := a.Create(ctx, p, docPath, body, tp)
		writeResult(w, http.StatusCreated, res, err)
	case http.MethodPut:
		res, err := a.Set(ctx, p, docPath, body, ifVersion, tp)
		writeResult(w, http.StatusOK, res, err)
	case http.MethodPatch:
		var mask []string
		if m := r.URL.Query().Get("updateMask"); m != "" {
			mask = strings.Split(m, ",")
		}
		res, err := a.Update(ctx, p, docPath, body, mask, ifVersion, tp)
		writeResult(w, http.StatusOK, res, err)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func writeResult(w http.ResponseWriter, ok int, res WriteResult, err error) {
	if err != nil {
		fail(w, err)
		return
	}
	w.Header().Set("ETag", strconv.Quote(strconv.FormatUint(res.Version, 10)))
	reply(w, ok, res)
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, err error) {
	status := Status(err)
	msg := err.Error()
	if status == http.StatusInternalServerError {
		msg = "internal error"
	}
	reply(w, status, map[string]string{"error": msg})
}
