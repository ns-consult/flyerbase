// Package edgelimits sends requests through a real Envoy with the listener,
// routes and filters that Envoy Gateway makes of deploy/gateway, to check
// that one client can't use up a route's requests. hack/edge-limits.sh runs
// it; without EDGE_XDS and ENVOY it is skipped.
package edgelimits

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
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

// envoy starts Envoy with the translated configuration in EDGE_XDS, every
// cluster of it leading to backend, and returns its address.
func envoy(t *testing.T, backend string) string {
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
	bhost, bport, _ := net.SplitHostPort(backend)
	to := object{"socketAddress": object{"address": bhost, "portValue": atoi(t, bport)}}
	cluster := func(name string) {
		if name == "" || seen[name] {
			return
		}
		seen[name] = true
		clusters = append(clusters, object{"name": name, "type": "STATIC", "loadAssignment": object{"clusterName": name,
			"endpoints": []any{object{"lbEndpoints": []any{object{"endpoint": object{"address": to}}}}}}})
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
	conf, err := json.Marshal(object{"staticResources": object{"listeners": []any{listener}, "clusters": clusters}})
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

func TestOneClientCannotUseUpARoute(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/jwks.json") {
			_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: key.Public(), KeyID: "k", Algorithm: "ES256", Use: "sig"}}})
		}
	}))
	defer backend.Close()
	addr := envoy(t, backend.Listener.Addr().String())

	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: jose.JSONWebKey{Key: key, KeyID: "k"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	from := func(ip, path, sub string) caller {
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
