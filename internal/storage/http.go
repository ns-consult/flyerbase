package storage

import (
	"context"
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

	"github.com/ns-consult/flyerbase/internal/caller"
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
//	GET /v1/buckets                                       the buckets with a file, for a console
//
// With FirebaseBuckets it also answers Firebase's own SDK (see firebase).
func (a *API) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("PUT /v1/buckets/{bucket}/objects/{name...}", a.put)
	mux.HandleFunc("GET /v1/buckets/{bucket}/objects/{name...}", a.get)
	mux.HandleFunc("POST /v1/buckets/{bucket}/objects/{name...}", a.register)
	mux.HandleFunc("DELETE /v1/buckets/{bucket}/objects/{name...}", a.delete)
	mux.HandleFunc("GET /v1/buckets/{bucket}/objects", a.list)
	mux.HandleFunc("GET /v1/buckets", a.buckets)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.Handle("GET /metrics", telemetry.MetricsHandler())
	if len(a.FirebaseBuckets) > 0 {
		mux.HandleFunc(firebasePrefix, a.firebase)
	}
	return otelhttp.NewHandler(a.atOneTime(mux), "storage")
}

// condition reads If-None-Match, which only may ask for a new file.
func condition(r *http.Request) (context.Context, error) {
	vs := r.Header.Values("If-None-Match")
	if len(vs) == 0 {
		return r.Context(), nil
	}
	if len(vs) != 1 || vs[0] != "*" {
		return nil, fmt.Errorf("%w: If-None-Match must be *", ErrBadInput)
	}
	return onlyNew(r.Context()), nil
}

func (a *API) put(w http.ResponseWriter, r *http.Request) {
	p, err := a.Auth.Principal(r)
	if err != nil {
		fail(w, err)
		return
	}
	ctx, err := condition(r)
	if err != nil {
		fail(w, err)
		return
	}
	body := http.MaxBytesReader(w, r.Body, a.maxSize())
	obj, err := a.Upload(ctx, p, r.PathValue("bucket"), r.PathValue("name"), body, r.ContentLength,
		strings.TrimSpace(r.Header.Get("Content-Type")))
	if err != nil {
		fail(w, err)
		return
	}
	reply(w, http.StatusCreated, obj)
}

// register handles POST /v1/buckets/{bucket}/objects/{name...}:
// with copyFrom, copies (or moves when move=true) an object inside the bucket;
// without copyFrom, registers an object copied into the store directly (201 new, 200 known).
func (a *API) register(w http.ResponseWriter, r *http.Request) {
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
	if q.Has("copyFrom") || q.Has("move") {
		a.copyObject(w, r, p, q)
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

func (a *API) copyObject(w http.ResponseWriter, r *http.Request, p caller.Principal, q url.Values) {
	srcs := q["copyFrom"]
	if len(srcs) != 1 || srcs[0] == "" {
		fail(w, fmt.Errorf("%w: copyFrom must be a single non-empty object name", ErrBadInput))
		return
	}
	move := false
	if q.Has("move") {
		moves := q["move"]
		if len(moves) != 1 {
			fail(w, fmt.Errorf("%w: duplicate move parameter", ErrBadInput))
			return
		}
		switch moves[0] {
		case "true":
			move = true
		case "false":
			move = false
		default:
			fail(w, fmt.Errorf("%w: move must be true or false", ErrBadInput))
			return
		}
	}
	if r.ContentLength > 0 {
		fail(w, fmt.Errorf("%w: copy request must not have a body", ErrBadInput))
		return
	}
	if r.Body != nil {
		var buf [1]byte
		n, err := io.LimitReader(r.Body, 1).Read(buf[:])
		if n > 0 || (err != nil && !errors.Is(err, io.EOF)) {
			fail(w, fmt.Errorf("%w: copy request must not have a body", ErrBadInput))
			return
		}
	}
	ctx, err := condition(r)
	if err != nil {
		fail(w, err)
		return
	}
	obj, err := a.Copy(ctx, p, r.PathValue("bucket"), srcs[0], r.PathValue("name"), move)
	if err != nil {
		fail(w, err)
		return
	}
	reply(w, http.StatusCreated, obj)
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
	q, qerr := url.ParseQuery(r.URL.RawQuery)
	hasDownload := q.Has("download")
	if !hasDownload && qerr != nil {
		for part := range strings.SplitSeq(r.URL.RawQuery, "&") {
			k, _, _ := strings.Cut(part, "=")
			if k == "download" {
				hasDownload = true
				break
			}
			if uk, uerr := url.QueryUnescape(k); uerr == nil && uk == "download" {
				hasDownload = true
				break
			}
		}
	}
	if hasDownload && qerr != nil {
		fail(w, fmt.Errorf("%w: query: %w", ErrBadInput, qerr))
		return
	}
	var (
		u   string
		exp time.Time
	)
	if hasDownload {
		u, exp, err = a.SignedDownloadURL(r.Context(), p, r.PathValue("bucket"), r.PathValue("name"), q.Get("download"))
	} else {
		u, exp, err = a.SignedURL(r.Context(), p, r.PathValue("bucket"), r.PathValue("name"))
	}
	if err != nil {
		fail(w, err)
		return
	}
	if q.Get("alt") == "url" {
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

func (a *API) buckets(w http.ResponseWriter, r *http.Request) {
	p, err := a.Auth.Principal(r)
	if err != nil {
		fail(w, err)
		return
	}
	names, err := a.Buckets(r.Context(), p)
	if err != nil {
		fail(w, err)
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	reply(w, http.StatusOK, map[string]any{"buckets": names})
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
		if errors.Is(err, ErrMoveDeleteFailed) {
			msg = ErrMoveDeleteFailed.Error()
		} else {
			msg = "internal error"
		}
	case http.StatusUnauthorized:
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
		msg = "invalid token"
	}
	reply(w, status, map[string]string{"error": msg})
}
