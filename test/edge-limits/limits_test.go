// Package edgelimits sends requests through a real Envoy with the listener,
// routes and filters that Envoy Gateway makes of deploy/gateway, to check
// that one client can't use up a route's requests. hack/edge-limits.sh runs
// it; without EDGE_XDS and ENVOY it is skipped.
package edgelimits

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"sigs.k8s.io/yaml"
)

const (
	host     = "demo-dev.flyerbase.localhost"
	issuer   = "http://" + host + "/auth"
	audience = "fb-demo-dev"
)

type object = map[string]any

// setup is what a test changes in the translated configuration.
type setup struct {
	to      map[string]string // where a cluster leads, if not to the test's one backend
	weights map[string]int    // of the clusters that share a route
	admin   string            // the address of Envoy's own pages, if there are to be any
	dead    string            // an address where nobody listens, the second one of every route's cluster
}

// envoy starts Envoy with the translated configuration in EDGE_XDS, every
// cluster of it leading to backend, and returns its address.
func envoy(t *testing.T, backend string, s setup) string {
	t.Helper()
	bin, xds := os.Getenv("ENVOY"), os.Getenv("EDGE_XDS")
	if bin == "" || xds == "" {
		t.Skip("hack/edge-limits.sh sets ENVOY and EDGE_XDS")
	}
	raw, err := os.ReadFile(xds)
	if err != nil {
		t.Fatal(err)
	}
	var dump struct {
		XDS map[string]struct{ Configs []object }
	}
	if err := yaml.Unmarshal(raw, &dump); err != nil {
		t.Fatal(err)
	}
	var listener object
	routes := map[string]any{}
	clusters := []any{}
	seen := map[string]bool{}
	cluster := func(name string) {
		if name == "" || seen[name] {
			return
		}
		seen[name] = true
		addr := backend
		if s.to[name] != "" {
			addr = s.to[name]
		}
		bhost, bport, _ := net.SplitHostPort(addr)
		endpoint := object{"address": object{"socketAddress": object{"address": bhost, "portValue": atoi(t, bport)}}}
		// The name that the real cluster looks up, which autoHostRewrite takes.
		walk(dump.XDS, func(o object) {
			if la, ok := o["loadAssignment"].(object); ok && o["name"] == name {
				walk(la, func(o object) {
					if sa, ok := o["socketAddress"].(object); ok {
						endpoint["hostname"] = sa["address"]
					}
				})
			}
		})
		endpoints := []any{object{"endpoint": endpoint}}
		if s.dead != "" && strings.Contains(name, "route/") {
			dhost, dport, _ := net.SplitHostPort(s.dead)
			endpoints = append(endpoints, object{"endpoint": object{"address": object{"socketAddress": object{"address": dhost, "portValue": atoi(t, dport)}}}})
		}
		clusters = append(clusters, object{"name": name, "type": "STATIC", "loadAssignment": object{"clusterName": name,
			"endpoints": []any{object{"lbEndpoints": endpoints}}}})
	}
	walk(dump.XDS, func(o object) {
		if rc, ok := o["routeConfig"].(object); ok {
			delete(rc, "@type")
			routes[rc["name"].(string)] = rc
		}
		if l, ok := o["listener"].(object); ok && strings.Contains(l["name"].(string), "flyerbase-edge") {
			delete(l, "@type")
			listener = l
		}
		if c, ok := o["cluster"].(string); ok {
			cluster(c)
		}
		if w, ok := o["weightedClusters"].(object); ok {
			kept := []any{}
			for _, c := range w["clusters"].([]any) {
				c := c.(object)
				name := c["name"].(string)
				cluster(name)
				if n, ok := s.weights[name]; ok {
					c["weight"] = n
				}
				if c["weight"] != 0 {
					kept = append(kept, c)
				}
			}
			w["clusters"] = kept
		}
	})
	if listener == nil || len(routes) == 0 {
		t.Fatalf("no listener or routes in %s", xds)
	}
	port := freePort(t)
	listener["address"] = object{"socketAddress": object{"address": "127.0.0.1", "portValue": port}}
	// The routes in place of the control plane they would come from, and no
	// access log, whose cluster isn't here.
	walk(listener, func(o object) {
		delete(o, "accessLog")
		if rds, ok := o["rds"].(object); ok {
			o["routeConfig"] = routes[rds["routeConfigName"].(string)]
			delete(o, "rds")
		}
	})
	all := object{"staticResources": object{"listeners": []any{listener}, "clusters": clusters}}
	if s.admin != "" {
		ahost, aport, _ := net.SplitHostPort(s.admin)
		all["admin"] = object{"address": object{"socketAddress": object{"address": ahost, "portValue": atoi(t, aport)}}}
	}
	conf, err := json.Marshal(all)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "envoy.json")
	if err := os.WriteFile(file, conf, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, bin, "-c", file, "--log-level", "error", "--use-dynamic-base-id")
	var log strings.Builder
	cmd.Stdout, cmd.Stderr = &log, &log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		_ = cmd.Wait()
		if t.Failed() {
			t.Log(log.String())
		}
	})
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	for range 100 {
		if c, err := net.Dial("tcp", addr); err == nil {
			_ = c.Close()
			return addr
		}
		time.Sleep(100 * time.Millisecond)
	}
	cancel()
	_ = cmd.Wait()
	t.Fatalf("envoy did not start: %s", log.String())
	return ""
}

// walk calls f on every object in v.
func walk(v any, f func(object)) {
	switch v := v.(type) {
	case map[string]struct{ Configs []object }:
		for _, x := range v {
			for _, c := range x.Configs {
				walk(c, f)
			}
		}
	case object:
		f(v)
		for _, x := range v {
			walk(x, f)
		}
	case []any:
		for _, x := range v {
			walk(x, f)
		}
	}
}

func atoi(t *testing.T, s string) int {
	n, err := strconv.Atoi(s)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func freePort(t *testing.T) int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port
}

// caller sends requests from one address, with or without a token.
type caller struct {
	c      *http.Client
	url    string
	header http.Header
}

func (c caller) get(t *testing.T) *http.Response {
	req, _ := http.NewRequest(http.MethodGet, c.url, nil)
	req.Host = host
	for k, v := range c.header {
		req.Header[k] = v
	}
	res, err := c.c.Do(req)
	if err != nil {
		t.Error(err)
		return &http.Response{Header: http.Header{}}
	}
	_, _ = io.Copy(io.Discard, res.Body)
	_ = res.Body.Close()
	return res
}

// flood keeps sending as fast as it can until stop, and counts the answers.
func (c caller) flood(t *testing.T, stop <-chan struct{}) (ok, refused *atomic.Int64, wait func()) {
	ok, refused = new(atomic.Int64), new(atomic.Int64)
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				switch c.get(t).StatusCode {
				case http.StatusOK:
					ok.Add(1)
				case http.StatusTooManyRequests:
					refused.Add(1)
				}
			}
		})
	}
	return ok, refused, wg.Wait
}

// edge starts Envoy in front of a backend that has the Auth API's keys and
// gives every other request to handler. It returns a function that makes a
// caller at an address, with a token if sub isn't empty.
func edge(t *testing.T, handler http.HandlerFunc) func(ip, path, sub string) caller {
	return edgeWith(t, handler, setup{})
}

func edgeWith(t *testing.T, handler http.HandlerFunc, s setup) func(ip, path, sub string) caller {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/jwks.json") {
			_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: key.Public(), KeyID: "k", Algorithm: "ES256", Use: "sig"}}})
			return
		}
		handler(w, r)
	}))
	t.Cleanup(backend.Close)
	addr := envoy(t, backend.Listener.Addr().String(), s)

	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: jose.JSONWebKey{Key: key, KeyID: "k"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return func(ip, path, sub string) caller {
		d := net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP(ip)}}
		c := caller{url: "http://" + addr + path, header: http.Header{},
			c: &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DialContext: d.DialContext, MaxIdleConnsPerHost: 32}}}
		if sub != "" {
			tok, err := jwt.Signed(signer).Claims(jwt.Claims{Issuer: issuer, Subject: sub, Audience: jwt.Audience{audience},
				Expiry: jwt.NewNumericDate(time.Now().Add(time.Hour))}).Serialize()
			if err != nil {
				t.Fatal(err)
			}
			c.header.Set("Authorization", "Bearer "+tok)
		}
		return c
	}
}

// What a browser app asks for is there: every call of the web SDK, and nothing of
// the Data API that is only for the environment itself.
func TestDataAPIRoutes(t *testing.T) {
	var got string
	from := edge(t, func(_ http.ResponseWriter, r *http.Request) { got = r.URL.Path })
	for path, want := range map[string]int{
		"/v1/documents/posts/p":    200,
		"/v1/query":                200,
		"/v1/aggregate":            200,
		"/v1/search":               200,
		"/v1/batch":                200,
		"/v1/transactions/commit":  200,
		"/v1/queues/mail/tasks":    200,
		"/v1/topics/news/messages": 200,
		"/v1/listen":               200,
		"/v1/buckets/b/objects/o":  200,
		"/v1/transactions":         404,
		"/v1/collections":          404,
		"/v1/missing":              404,
		"/metrics":                 404,
	} {
		got = ""
		if res := from("127.0.0.9", path, "somebody").get(t); res.StatusCode != want || want == 200 && got != path {
			t.Errorf("%s: %d as %q, want %d", path, res.StatusCode, got, want)
		}
		// The token is checked here too.
		if want == http.StatusOK {
			bad := from("127.0.0.9", path, "")
			bad.header.Set("Authorization", "Bearer not.a.token")
			if res := bad.get(t); res.StatusCode != http.StatusUnauthorized {
				t.Errorf("%s with a bad token: %d", path, res.StatusCode)
			}
		}
	}
}

func TestOneClientCannotUseUpARoute(t *testing.T) {
	from := edge(t, func(http.ResponseWriter, *http.Request) {})

	for _, tc := range []struct {
		name            string
		greedy          caller
		most            int64 // the greedy one gets a second
		others, refused []caller
	}{
		{"a signed-in caller", from("127.0.0.2", "/v1/documents/posts/p", "greedy"), 300,
			[]caller{from("127.0.0.2", "/v1/documents/posts/p", "calm"), from("127.0.0.2", "/v1/documents/posts/p", ""), from("127.0.0.3", "/v1/documents/posts/p", "")},
			// Another address and another token of the same caller.
			[]caller{from("127.0.0.3", "/v1/documents/posts/p", "greedy")}},
		{"an address without a token", from("127.0.0.4", "/v1/documents/posts/p", ""), 100,
			[]caller{from("127.0.0.4", "/v1/documents/posts/p", "calm"), from("127.0.0.5", "/v1/documents/posts/p", "")},
			[]caller{func() caller {
				// Saying who you are without a token changes nothing.
				c := from("127.0.0.4", "/v1/documents/posts/p", "")
				c.header.Set("X-Flyerbase-Caller", "somebody")
				return c
			}()}},
		{"sign-in from an address", from("127.0.0.6", "/auth/v1/token", ""), 20,
			[]caller{from("127.0.0.7", "/auth/v1/token", "")}, nil},
		{"a public function with limits of its own", from("127.0.0.8", "/functions/export", ""), 5,
			// The same address at another function, and a caller at this one.
			[]caller{from("127.0.0.8", "/functions/hello", ""), from("127.0.0.8", "/functions/export", "calm")}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stop := make(chan struct{})
			began := time.Now()
			ok, refused, wait := tc.greedy.flood(t, stop)
			for refused.Load() == 0 && time.Since(began) < 10*time.Second {
				time.Sleep(5 * time.Millisecond)
			}
			// While it goes on, everybody else is served.
			for range 20 {
				for i, o := range tc.others {
					if res := o.get(t); res.StatusCode != http.StatusOK {
						t.Errorf("another client (%d) got %d", i, res.StatusCode)
					}
				}
				time.Sleep(50 * time.Millisecond)
			}
			for i, o := range tc.refused {
				n := 0
				for range 40 {
					if o.get(t).StatusCode == http.StatusTooManyRequests {
						n++
					}
				}
				if n < 20 {
					t.Errorf("the same client by another way (%d) was refused %d times of 40", i, n)
				}
			}
			close(stop)
			wait()
			secs := int64(time.Since(began).Seconds()) + 2
			if refused.Load() == 0 || ok.Load() > tc.most*secs {
				t.Errorf("%d served and %d refused in %d s, want at most %d a second", ok.Load(), refused.Load(), secs, tc.most)
			}
			// The refusal says when to come back.
			var last *http.Response
			for range 2 * tc.most {
				if last = tc.greedy.get(t); last.StatusCode == http.StatusTooManyRequests {
					break
				}
			}
			if ra := last.Header.Get("Retry-After"); last.StatusCode == http.StatusTooManyRequests && ra == "" {
				t.Errorf("a 429 without Retry-After: %v", last.Header)
			}
			t.Logf("%d served, %d refused in %d s", ok.Load(), refused.Load(), secs)
		})
	}

	// Everyone without a token together has a ceiling of their own.
	stop := make(chan struct{})
	var waits []func()
	var over atomic.Int64
	for i := range 12 {
		_, refused, wait := from(fmt.Sprintf("127.0.1.%d", i+1), "/v1/documents/posts/p", "").flood(t, stop)
		waits = append(waits, func() { wait(); over.Add(refused.Load()) })
	}
	calm := from("127.0.0.3", "/v1/documents/posts/p", "calm")
	time.Sleep(200 * time.Millisecond)
	for range 40 {
		if res := calm.get(t); res.StatusCode != http.StatusOK {
			t.Errorf("a signed-in caller got %d while twelve addresses sent requests without a token", res.StatusCode)
		}
		time.Sleep(20 * time.Millisecond)
	}
	close(stop)
	for _, w := range waits {
		w()
	}
	if over.Load() == 0 {
		t.Error("twelve addresses were never refused")
	}
}

// A public Function gets the request as it was sent, but for the start of the
// path. The routes are those of internal/functions/testdata/public.
func TestPublicFunction(t *testing.T) {
	type request struct {
		method, uri, host string
		header            http.Header
		size              int64
		sum               [32]byte
	}
	var last request
	calls := 0
	from := edge(t, func(w http.ResponseWriter, r *http.Request) {
		h := sha256.New()
		n, _ := io.Copy(h, r.Body)
		last, calls = request{r.Method, r.RequestURI, r.Host, r.Header, n, [32]byte(h.Sum(nil))}, calls+1
		w.Header().Set("X-From", "the function")
		w.WriteHeader(http.StatusTeapot)
	})
	send := func(c caller, method string, body []byte) *http.Response {
		t.Helper()
		req, _ := http.NewRequest(method, c.url, bytes.NewReader(body))
		req.Host = host
		for k, v := range c.header {
			req.Header[k] = v
		}
		res, err := c.c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		return res
	}

	// A form with a file of 40 MB, and a query that must stay as it is.
	var form bytes.Buffer
	mw := multipart.NewWriter(&form)
	part, err := mw.CreateFormFile("file", "video.mp4")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.CopyN(part, rand.Reader, 40<<20)
	_ = mw.Close()
	c := from("127.0.0.2", "/functions/hello/a%20b/c?d=e%2Ff&d=g", "alice")
	c.header.Set("Content-Type", mw.FormDataContentType())
	c.header.Set("X-Jwt-Payload", "made up")
	c.header.Set("X-Custom", "kept")
	res := send(c, http.MethodPut, form.Bytes())
	if res.StatusCode != http.StatusTeapot || res.Header.Get("X-From") != "the function" {
		t.Errorf("answer: %d %v", res.StatusCode, res.Header)
	}
	if last.method != http.MethodPut || last.uri != "/a%20b/c?d=e%2Ff&d=g" || last.host != "hello.fb-demo-dev.svc.cluster.local" {
		t.Errorf("the function got %s %s for %s", last.method, last.uri, last.host)
	}
	if last.size != int64(form.Len()) || last.sum != sha256.Sum256(form.Bytes()) {
		t.Errorf("the function got a body of %d bytes, not the %d that were sent", last.size, form.Len())
	}
	for k, want := range map[string]string{
		"Authorization": c.header.Get("Authorization"), "Content-Type": mw.FormDataContentType(), "X-Custom": "kept", "X-Jwt-Payload": "",
		"X-Flyerbase-Caller": "alice", "X-Forwarded-Host": host, "X-Forwarded-Prefix": "/functions/hello",
	} {
		if got := last.header.Get(k); got != want {
			t.Errorf("%s: %q, want %q", k, got, want)
		}
	}

	for path, want := range map[string]string{"/functions/hello": "/", "/functions/hello/": "/", "/functions/hello?a=b": "/?a=b"} {
		if send(from("127.0.0.2", path, ""), http.MethodPost, nil); last.uri != want {
			t.Errorf("%s reached the function as %s, want %s", path, last.uri, want)
		}
	}
	if last.header.Get("X-Flyerbase-Caller") != "" {
		t.Error("a request without a token has a caller")
	}

	before := calls
	bad := from("127.0.0.2", "/functions/hello", "")
	bad.header.Set("Authorization", "Bearer not.a.token")
	if res := send(bad, http.MethodGet, nil); res.StatusCode != http.StatusUnauthorized {
		t.Errorf("a bad token got %d, want 401", res.StatusCode)
	}
	for _, path := range []string{"/functions/hello2", "/functions/", "/functions/other"} {
		if res := send(from("127.0.0.2", path, ""), http.MethodGet, nil); res.StatusCode != http.StatusNotFound {
			t.Errorf("%s got %d, want 404", path, res.StatusCode)
		}
	}
	if calls != before {
		t.Errorf("%d requests reached a function that shouldn't have", calls-before)
	}
}
