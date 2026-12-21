package openapi

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"sync"
)

// Middleware wraps h so that every exchange it serves is checked against
// spec, and calls report with each mismatch. The response is passed
// through unchanged. Tests use openapitest.Handler; the emulator uses this
// directly with -check-openapi, so SDK tests are checked too.
func Middleware(spec *Spec, h http.Handler, report func(error)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req []byte
		if r.Body != nil {
			var err error
			if req, err = io.ReadAll(r.Body); err != nil {
				report(fmt.Errorf("%w: reading the request body: %w", ErrMismatch, err))
			}
			r.Body = io.NopCloser(bytes.NewReader(req))
		}
		rec := &recorder{ResponseWriter: w}
		h.ServeHTTP(rec, r)
		rec.mu.Lock()
		defer rec.mu.Unlock()
		if rec.status == 0 {
			rec.status = http.StatusOK
		}
		err := spec.Check(Exchange{
			Method: r.Method, Path: r.URL.Path, RequestType: r.Header.Get("Content-Type"), Request: req,
			Status: rec.status, Header: w.Header(), Response: rec.body.Bytes(),
		})
		if err != nil {
			report(err)
		}
	})
}

type recorder struct {
	http.ResponseWriter
	mu     sync.Mutex
	status int
	body   bytes.Buffer
}

func (r *recorder) WriteHeader(code int) {
	r.mu.Lock()
	if r.status == 0 {
		r.status = code
	}
	r.mu.Unlock()
	r.ResponseWriter.WriteHeader(code)
}

func (r *recorder) Write(b []byte) (int, error) {
	r.mu.Lock()
	if r.status == 0 {
		r.status = http.StatusOK
	}
	r.body.Write(b)
	r.mu.Unlock()
	return r.ResponseWriter.Write(b)
}

func (r *recorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }
