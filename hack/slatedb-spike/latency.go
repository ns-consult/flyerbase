package main

import (
	"net/http"
	"net/http/httputil"
	"net/url"
	"time"
)

// slowProxy forwards to an S3 endpoint, adding delay before each request,
// to model a remote object store (S3 first-byte latency is tens of ms)
// in front of a local SeaweedFS.
func slowProxy(target string, delay time.Duration) (http.Handler, error) {
	u, err := url.Parse(target)
	if err != nil {
		return nil, err
	}
	rp := httputil.NewSingleHostReverseProxy(u)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(delay)
		rp.ServeHTTP(w, r)
	}), nil
}
