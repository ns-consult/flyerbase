package storage

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/ns-consult/flyerbase/internal/telemetry"
)

// Handler serves the API.
//
//	PUT /v1/buckets/{bucket}/objects/{name...}            upload (Content-Length and Content-Type required)
//	GET /v1/buckets/{bucket}/objects/{name...}            307 to a signed URL
//	GET /v1/buckets/{bucket}/objects/{name...}?alt=url    the signed URL as JSON
//	POST /v1/buckets/{bucket}/objects/{name...}           register an object copied into the store
//	DELETE /v1/buckets/{bucket}/objects/{name...}         delete
//	GET /v1/buckets/{bucket}/objects?folder=NAME          what is in a folder, in pages
func (a *API) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("PUT /v1/buckets/{bucket}/objects/{name...}", a.put)
	mux.HandleFunc("GET /v1/buckets/{bucket}/objects/{name...}", a.get)
	mux.HandleFunc("POST /v1/buckets/{bucket}/objects/{name...}", a.register)
	mux.HandleFunc("DELETE /v1/buckets/{bucket}/objects/{name...}", a.delete)
	mux.HandleFunc("GET /v1/buckets/{bucket}/objects", a.list)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.Handle("GET /metrics", telemetry.MetricsHandler())
	return otelhttp.NewHandler(mux, "storage")
}

func (a *API) put(w http.ResponseWriter, r *http.Request) {
	p, err := a.Auth.Principal(r)
	if err != nil {
		fail(w, err)
		return
	}
	body := http.MaxBytesReader(w, r.Body, a.maxSize())
	obj, err := a.Upload(r.Context(), p, r.PathValue("bucket"), r.PathValue("name"), body, r.ContentLength,
		strings.TrimSpace(r.Header.Get("Content-Type")))
	if err != nil {
		fail(w, err)
		return
	}
	reply(w, http.StatusCreated, obj)
}

// register takes an optional JSON body of RegisterOptions. 201 when the
// object was registered now, 200 when it was known already.
func (a *API) register(w http.ResponseWriter, r *http.Request) {
	p, err := a.Auth.Principal(r)
	if err != nil {
		fail(w, err)
		return
	}
	var opts RegisterOptions
	if r.ContentLength != 0 {
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&opts); err != nil && !errors.Is(err, io.EOF) {
			fail(w, fmt.Errorf("%w: body: %w", ErrBadInput, err))
			return
		}
	}
	obj, err := a.Register(r.Context(), p, r.PathValue("bucket"), r.PathValue("name"), opts)
	if err != nil {
		fail(w, err)
		return
	}
	status := http.StatusOK
	if obj.Registered {
		status = http.StatusCreated
	}
	reply(w, status, obj)
}

func (a *API) delete(w http.ResponseWriter, r *http.Request) {
	p, err := a.Auth.Principal(r)
	if err != nil {
		fail(w, err)
		return
	}
	obj, err := a.Delete(r.Context(), p, r.PathValue("bucket"), r.PathValue("name"))
	if err != nil {
		fail(w, err)
		return
	}
	reply(w, http.StatusOK, obj)
}

func (a *API) get(w http.ResponseWriter, r *http.Request) {
	p, err := a.Auth.Principal(r)
	if err != nil {
		fail(w, err)
		return
	}
	u, exp, err := a.SignedURL(r.Context(), p, r.PathValue("bucket"), r.PathValue("name"))
	if err != nil {
		fail(w, err)
		return
	}
	if r.URL.Query().Get("alt") == "url" {
		reply(w, http.StatusOK, map[string]string{"url": u, "expiresAt": exp.UTC().Format(time.RFC3339)})
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	http.Redirect(w, r, u, http.StatusTemporaryRedirect)
}

// list takes the query parameters folder, pageSize and pageToken.
func (a *API) list(w http.ResponseWriter, r *http.Request) {
	p, err := a.Auth.Principal(r)
	if err != nil {
		fail(w, err)
		return
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		fail(w, fmt.Errorf("%w: query: %w", ErrBadInput, err))
		return
	}
	opts := ListOptions{PageToken: q.Get("pageToken")}
	if q.Has("pageSize") {
		if opts.PageSize, err = strconv.Atoi(q.Get("pageSize")); err != nil || opts.PageSize < 1 {
			fail(w, badPageSize(q.Get("pageSize")))
			return
		}
	}
	l, err := a.List(r.Context(), p, r.PathValue("bucket"), q.Get("folder"), opts)
	if err != nil {
		fail(w, err)
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	reply(w, http.StatusOK, l)
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, err error) {
	status := Status(err)
	msg := err.Error()
	switch status {
	case http.StatusInternalServerError:
		slog.Error("storage request failed", "err", err)
		msg = "internal error"
	case http.StatusUnauthorized:
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
		msg = "invalid token"
	}
	reply(w, status, map[string]string{"error": msg})
}
