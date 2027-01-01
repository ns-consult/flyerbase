package edgelimits

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"sync/atomic"
	"testing"
)

// unavailable is gRPC's UNAVAILABLE, which Firebase's SDKs repeat by themselves.
const unavailable = "14"

// A replica that has just died gets requests until Kubernetes takes it out.
// Envoy sends such a request to another one, but not if more of it arrives
// before it tries again than it keeps, which is 64 KiB over HTTP/2. No
// replica has seen the request then, so the caller must hear that it may
// repeat it.
func TestLargeCommitsWhenAReplicaIsDead(t *testing.T) {
	t.Run("gRPC", func(t *testing.T) {
		largeCommits(t, "/google.firestore.v1.Firestore/Commit", "application/grpc", "200 ", "200 "+unavailable)
	})
	t.Run("REST", func(t *testing.T) {
		largeCommits(t, "/v1/projects/p/databases/(default)/documents:commit", "application/json", "200 ", "503 ")
	})
}

func largeCommits(t *testing.T, path, contentType, arrived, again string) {
	var reached atomic.Int64
	from := edgeWith(t, func(_ http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path {
			return // the keys of Firebase's tokens
		}
		_, _ = io.Copy(io.Discard, r.Body)
		reached.Add(1)
	}, setup{dead: net.JoinHostPort("127.0.0.2", strconv.Itoa(freePort(t)))})
	c := from("127.0.0.9", path, "somebody")
	c.header.Set("Content-Type", contentType)
	c.header.Set("Te", "trailers")
	tr := c.c.Transport.(*http.Transport)
	tr.Protocols = new(http.Protocols)
	tr.Protocols.SetUnencryptedHTTP2(true)

	// commit answers with the status and gRPC's.
	commit := func(size int) string {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, c.url, bytes.NewReader(make([]byte, size)))
		if err != nil {
			t.Fatal(err)
		}
		req.Host, req.Header = host, c.header
		res, err := c.c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		_, _ = io.Copy(io.Discard, res.Body)
		return fmt.Sprint(res.StatusCode, " ", res.Header.Get("Grpc-Status"))
	}

	// A small one is always passed on to the replica that lives.
	for range 10 {
		if got := commit(1000); got != arrived {
			t.Errorf("a small commit: %s", got)
		}
	}
	if n := reached.Swap(0); n != 10 {
		t.Errorf("%d of 10 small commits arrived", n)
	}

	got := map[string]int{}
	for range 20 {
		got[commit(9<<20)]++
	}
	if got[again] == 0 || got[arrived]+got[again] != 20 {
		t.Errorf("large commits by status: %v, want only %q and some of %q", got, arrived, again)
	}
	if n := reached.Load(); n != int64(got[arrived]) {
		t.Errorf("%d large commits arrived, but %d were answered", n, got[arrived])
	}
}
