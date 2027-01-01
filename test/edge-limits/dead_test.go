package edgelimits

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

// A replica that has just died gets requests until Kubernetes takes it out.
// Envoy sends such a request to another one, but not if more of it arrives
// before it tries again than it keeps, which is 64 KiB over HTTP/2. No
// replica has seen the request then, so the caller must hear that it may
// repeat it: every route with a retry says so.
func TestLargeRequestsWhenAReplicaIsDead(t *testing.T) {
	// 14 is gRPC's UNAVAILABLE, which Firebase's SDKs repeat by themselves.
	t.Run("gRPC", func(t *testing.T) {
		largeRequests(t, host, "/google.firestore.v1.Firestore/Commit", "application/grpc", "200 14")
	})
	for name, path := range map[string]string{
		"Firestore REST": "/v1/projects/p/databases/(default)/documents:commit",
		"data":           "/v1/batch",
		"storage":        "/v1/buckets/b/objects/o",
		"realtime":       "/v1/listen",
		"config":         "/ofrep/v1/evaluate/flags",
		"hosting":        "/page",
		"deploy":         "/v1/sites/s",
		"flags":          "/v1/flags/f",
		"function":       "/functions/hello",
	} {
		t.Run(name, func(t *testing.T) {
			at := host
			if name == "hosting" {
				at = "www." + host
			}
			largeRequests(t, at, path, "application/json", "503 ")
		})
	}
}

func largeRequests(t *testing.T, at, path, contentType, again string) {
	const arrived = "200 "
	var reached atomic.Int64
	from := edgeWith(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Test") == "" {
			return // the keys of Firebase's tokens
		}
		_, _ = io.Copy(io.Discard, r.Body)
		reached.Add(1)
		if r.Header.Get("X-Test") == "full" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInsufficientStorage)
			_, _ = w.Write([]byte(`{"error":"full"}`))
		}
	}, setup{dead: net.JoinHostPort("127.0.0.2", strconv.Itoa(freePort(t)))})

	// send answers with the status and gRPC's, and the body. Each request
	// comes from an address of its own, so that none meets a limit.
	sent := 0
	send := func(test string, size int) (string, string) {
		sent++
		c := from(fmt.Sprintf("127.0.1.%d", sent), path, fmt.Sprint("caller", sent))
		c.header.Set("Content-Type", contentType)
		c.header.Set("Te", "trailers")
		c.header.Set("X-Test", test)
		tr := c.c.Transport.(*http.Transport)
		tr.Protocols = new(http.Protocols)
		tr.Protocols.SetUnencryptedHTTP2(true)
		defer tr.CloseIdleConnections()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, c.url, bytes.NewReader(make([]byte, size)))
		if err != nil {
			t.Fatal(err)
		}
		req.Host, req.Header = at, c.header
		res, err := c.c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		body, _ := io.ReadAll(res.Body)
		return fmt.Sprint(res.StatusCode, " ", res.Header.Get("Grpc-Status")), string(body)
	}

	// A small one is always passed on to the replica that lives.
	for range 10 {
		if got, _ := send("small", 1000); got != arrived {
			t.Errorf("a small request: %s", got)
		}
	}
	if n := reached.Swap(0); n != 10 {
		t.Errorf("%d of 10 small requests arrived", n)
	}

	got := map[string]int{}
	for range 20 {
		status, body := send("large", 9<<20)
		got[status]++
		// Now and then Envoy picks the dead replica for its second try too. Then
		// the 503 is its own, which says that it reached nobody.
		if status == "503 " && !strings.Contains(body, "can be sent again") && !strings.Contains(body, "remote connection failure") {
			t.Errorf("503 with %q", body)
		}
	}
	if got[again] == 0 || got[arrived]+got[again] != 20 {
		t.Errorf("large requests by status: %v, want only %q and some of %q", got, arrived, again)
	}
	if n := reached.Load(); n != int64(got[arrived]) {
		t.Errorf("%d large requests arrived, but %d were answered", n, got[arrived])
	}

	// A service's own 507 means something else and stays.
	if status, body := send("full", 1000); again == "503 " && (status != "507 " || body != `{"error":"full"}`) {
		t.Errorf("the service's 507 came as %s%q", status, body)
	}
}
