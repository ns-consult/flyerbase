package dataapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/telemetry"
)

// PayloadHeader carries unverified claims; see caller.PayloadHeader.
const PayloadHeader = caller.PayloadHeader

// Claims are the token claims the APIs understand.
type Claims = caller.Claims

// PrincipalFrom reads the caller from X-Jwt-Payload without verifying it.
func PrincipalFrom(r *http.Request) (Principal, error) {
	p, err := caller.PrincipalFrom(r)
	if errors.Is(err, caller.ErrBadClaims) {
		return p, ErrBadInput
	}
	return p, err
}

func (a *API) principal(r *http.Request) (Principal, error) {
	p, _, err := a.AuthenticateExpires(r)
	return p, err
}

// AuthenticateExpires is Authenticate that also returns when the caller's
// token expires (zero if it has no expiry).
func (a *API) AuthenticateExpires(r *http.Request) (Principal, time.Time, error) {
	p, exp, err := a.authenticator().PrincipalExpires(r)
	if errors.Is(err, caller.ErrBadClaims) {
		return p, exp, fmt.Errorf("%w: %w", ErrBadInput, err)
	}
	return p, exp, err
}

// Handler serves the API under /v1/documents/{path...}.
//
//	GET    /v1/documents/{path}?minVersion=N   read (&consistency=strong, &missing=rules)
//	POST   /v1/documents/{collection}/{id}     create (fails if it exists)
//	PUT    /v1/documents/{path}                set (If-Match: version optional)
//	PATCH  /v1/documents/{path}?updateMask=a,b update fields
//	DELETE /v1/documents/{path}                delete
//	POST   /v1/query                           structured query
//	POST   /v1/aggregate                       count, sum, avg over a query
//	POST   /v1/search                          semantic search (vector index)
//	POST   /v1/batch                           atomic batch of writes
//	POST   /v1/transactions/commit             writes plus the reads they depend on
//	GET    /v1/transactions?path=P&version=N   what was written together with a version
func (a *API) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/documents/", a.serve)
	mux.HandleFunc("POST /v1/query", a.serveQuery)
	mux.HandleFunc("POST /v1/aggregate", a.serveAggregate)
	mux.HandleFunc("GET /v1/collections", a.serveCollections)
	mux.HandleFunc("GET /v1/missing", a.serveMissing)
	mux.HandleFunc("GET /v1/transactions", a.serveTransactions)
	mux.HandleFunc("POST /v1/search", a.serveSearch)
	mux.HandleFunc("POST /v1/batch", a.serveCommit(false))
	mux.HandleFunc("POST /v1/transactions/commit", a.serveCommit(true))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.Handle("GET /metrics", telemetry.MetricsHandler())
	var h http.Handler = mux
	if a.Activity != nil {
		h = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/v1/") {
				a.Activity.Touch(r.Context())
			}
			mux.ServeHTTP(w, r)
		})
	}
	inner := a.oneTransaction(h)
	h = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if k := r.Header.Get(HeaderIdempotencyKey); k != "" {
			r = r.WithContext(WithIdempotencyKey(r.Context(), k))
		}
		inner.ServeHTTP(w, r)
	})
	return otelhttp.NewHandler(h, "dataapi")
}

func (a *API) serve(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	docPath := strings.TrimPrefix(r.URL.Path, "/v1/documents/")
	p, err := a.principal(r)
	if err != nil {
		fail(w, err)
		return
	}
	tp := r.Header.Get("Traceparent")
	if c, ok, err := causeFromHeaders(r.Header); err != nil {
		fail(w, err)
		return
	} else if ok {
		ctx = WithCause(ctx, c)
	}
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
		if c := r.URL.Query().Get("consistency"); c != "" {
			if err := checkConsistency(c); err != nil {
				fail(w, err)
				return
			}
			if c == ConsistencyStrong {
				if err := a.WaitStrong(ctx, docPath); err != nil {
					fail(w, err)
					return
				}
			}
		}
		d, err := a.Get(ctx, p, docPath, minV)
		if errors.Is(err, ErrNotFound) && a.Firestore != nil && r.URL.Query().Get("missing") == "rules" {
			// As in Firestore, the rules say who may know that nothing is there.
			if refused := a.authorize(ctx, p, "get", docPath, nil, nil); refused != nil {
				err = refused
			}
		}
		if err != nil {
			fail(w, err)
			return
		}
		w.Header().Set("ETag", strconv.Quote(strconv.FormatUint(d.Version, 10)))
		a.governanceHeader(w, p, docPath)
		reply(w, http.StatusOK, d)
		return
	case http.MethodDelete:
		res, err := a.Delete(ctx, p, docPath, ifVersion, tp)
		writeResult(w, http.StatusOK, res, err)
		return
	}

	var body map[string]any
	if err := event.Decode(json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)), &body); err != nil {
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

func (a *API) serveQuery(w http.ResponseWriter, r *http.Request) {
	p, err := a.principal(r)
	if err != nil {
		fail(w, err)
		return
	}
	var req QueryRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := event.Decode(dec, &req); err != nil {
		fail(w, fmt.Errorf("%w: %w", ErrBadInput, err))
		return
	}
	res, err := a.Query(r.Context(), p, req)
	if err != nil {
		fail(w, err)
		return
	}
	a.governanceHeader(w, p, req.Collection)
	reply(w, http.StatusOK, res)
}

func (a *API) serveAggregate(w http.ResponseWriter, r *http.Request) {
	p, err := a.principal(r)
	if err != nil {
		fail(w, err)
		return
	}
	var req AggregateRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := event.Decode(dec, &req); err != nil {
		fail(w, fmt.Errorf("%w: %w", ErrBadInput, err))
		return
	}
	res, err := a.Aggregate(r.Context(), p, req)
	if err != nil {
		fail(w, err)
		return
	}
	reply(w, http.StatusOK, res)
}

func (a *API) serveCommit(withReads bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, err := a.principal(r)
		if err != nil {
			fail(w, err)
			return
		}
		var req CommitRequest
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 10<<20))
		dec.DisallowUnknownFields()
		if err := event.Decode(dec, &req); err != nil {
			fail(w, fmt.Errorf("%w: %w", ErrBadInput, err))
			return
		}
		if !withReads && len(req.Reads)+len(req.Queries) > 0 {
			fail(w, fmt.Errorf("%w: reads and queries belong in /v1/transactions/commit", ErrBadInput))
			return
		}
		res, err := a.Commit(r.Context(), p, req)
		if err != nil {
			fail(w, err)
			return
		}
		reply(w, http.StatusOK, res)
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
	if status >= 500 {
		// The client sees little of a server-side failure; the log has it.
		slog.Error("dataapi: request failed", "status", status, "err", err)
	}
	body := map[string]any{}
	switch status {
	case http.StatusInternalServerError:
		msg = "internal error"
	case http.StatusInsufficientStorage:
		msg = "the commit log is full, so nothing was written; writes work again once an operator frees storage"
	case http.StatusGatewayTimeout:
		if errors.Is(err, ErrUnknownOutcome) {
			// Not "retry": a write that did commit would be applied twice.
			msg = "the write may have committed; read the document back before retrying"
			body["outcome"] = "unknown"
		} else {
			msg = "timed out"
		}
	case http.StatusUnauthorized:
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
		msg = "invalid token"
	case http.StatusServiceUnavailable:
		if Unavailable(err) {
			w.Header().Set("Retry-After", strconv.Itoa(RetryAfter))
			msg = "the database is starting; retry"
		}
		if errors.Is(err, ErrBusy) {
			err = ErrBusy // the rest is the server's own business
		}
		if errors.Is(err, ErrNotCommitted) || errors.Is(err, ErrBusy) {
			w.Header().Set("Retry-After", "1")
			msg = "not committed: " + strings.TrimPrefix(err.Error(), "not committed: ") + "; safe to retry"
		}
	}
	body["error"] = msg
	if vc := (*VersionConflict)(nil); errors.As(err, &vc) {
		// The document's version in the log: retry reads with it as
		// minVersion.
		body["path"], body["version"] = vc.Path, vc.Version
	}
	if m := (*MissingError)(nil); errors.As(err, &m) {
		body["missing"] = m.Paths
	}
	reply(w, status, body)
}

// WriteError writes err as the Data API's JSON error reply, with the status
// that Status gives.
func WriteError(w http.ResponseWriter, err error) { fail(w, err) }

// AuthenticateToken reads the caller from a bearer token that arrived
// in-band, and returns the token's expiry (zero if none).
func (a *API) AuthenticateToken(ctx context.Context, token string) (Principal, time.Time, error) {
	p, exp, err := a.authenticator().PrincipalFromToken(ctx, token)
	if errors.Is(err, caller.ErrBadClaims) {
		return p, exp, fmt.Errorf("%w: %w", ErrBadInput, err)
	}
	return p, exp, err
}
