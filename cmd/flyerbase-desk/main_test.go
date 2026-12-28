package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/desk"
	"github.com/ns-consult/flyerbase/internal/desk/desktest"
)

func TestParse(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{nil, "set -issuer"},
		{[]string{"-issuer", "https://auth.example"}, "set -auth"},
		{[]string{"-trust-payload-header", "-lease", "0s"}, "want a positive lease"},
		{[]string{"-trust-payload-header", "-lease", "3h"}, "no longer than the hold"},
		{[]string{"-trust-payload-header", "-sweep", "-1s"}, "negative"},
		{[]string{"-trust-payload-header", "extra"}, "unexpected arguments"},
		{[]string{"-trust-payload-header", "-realtime", "flyerbase-realtime:8080"}, "want the gateway's URL"},
		{[]string{"-trust-payload-header", "-realtime", "http://"}, "want the gateway's URL"},
		{[]string{"-trust-payload-header", "-realtime", "ws://flyerbase-realtime:8080"}, "want the gateway's URL"},
		{[]string{"-trust-payload-header", "-public-url", "https://desk.example.com"}, "needs -page-auth too"},
		{[]string{"-trust-payload-header", "-public-url", "http://desk.example.com", "-page-auth", "https://auth.example.com"}, "want https, or http to this machine"},
		{[]string{"-trust-payload-header", "-public-url", "https://desk.example.com", "-page-auth", "https://auth.example.com/?next=x"}, "no query"},
	} {
		if _, err := parse(tc.args); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: %v, want %q", tc.args, err, tc.want)
		}
	}
	c, err := parse([]string{"-issuer", "https://auth.example", "-auth", "http://flyerbase-auth:8080"})
	if err != nil || c.lease != desk.DefaultLease || c.maxHold != desk.DefaultMaxHold || c.sweep != time.Minute || c.dataURL != "http://flyerbase-data:8080" ||
		c.audience != "fb-demo-dev" {
		t.Fatalf("defaults %+v, %v", c, err)
	}
	if c.realtime != nil {
		t.Errorf("live feeds from %s without -realtime", c.realtime)
	}
	// The audience is the environment's, the one the Auth API mints tokens
	// for, unless -audience names another.
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"-project", "flyer", "-env", "prod"}, "fb-flyer-prod"},
		{[]string{"-project", "flyer", "-audience", "custom"}, "custom"},
	} {
		if c, err := parse(append([]string{"-trust-payload-header"}, tc.args...)); err != nil || c.audience != tc.want {
			t.Errorf("%q: audience %q, %v; want %q", tc.args, c.audience, err, tc.want)
		}
	}
}

// In local development the desk sends its own claims unsigned, with the
// desk role.
func TestDeskAuthDevelopment(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	if err := deskAuth(config{trustHeader: true})(r); err != nil {
		t.Fatal(err)
	}
	b, _ := base64.RawURLEncoding.DecodeString(r.Header.Get(caller.PayloadHeader))
	var c caller.Claims
	if err := json.Unmarshal(b, &c); err != nil || c.Sub != "flyerbase-desk" || c.Kind != "workload" || len(c.Roles) != 1 || c.Roles[0] != "desk" {
		t.Fatalf("claims %s, %v", b, err)
	}
}

// Otherwise it exchanges its service account token for its workload token.
func TestDeskAuthExchange(t *testing.T) {
	sa := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(sa, []byte("sa-jwt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	authAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/token" || r.FormValue("grant_type") != auth.GrantTokenExchange || r.FormValue("subject_token") != "sa-jwt" {
			http.Error(w, `{"error":"invalid_request"}`, http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(auth.Token{AccessToken: "desk-token", ExpiresIn: 3600})
	}))
	t.Cleanup(authAPI.Close)
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	if err := deskAuth(config{authURL: authAPI.URL, saToken: sa})(r); err != nil {
		t.Fatal(err)
	}
	if got := r.Header.Get("Authorization"); got != "Bearer desk-token" || r.Header.Get(caller.PayloadHeader) != "" {
		t.Fatalf("Authorization %q", got)
	}
	if err := deskAuth(config{authURL: authAPI.URL, saToken: filepath.Join(t.TempDir(), "missing")})(r); err == nil {
		t.Fatal("no service account token, no error")
	}
}

func TestHandler(t *testing.T) {
	c, err := parse([]string{"-trust-payload-header"})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(handler(t.Context(), c, &desk.Desk{Data: desk.Client{URL: "http://127.0.0.1:1"}}))
	t.Cleanup(srv.Close)
	res, err := http.Get(srv.URL + "/healthz")
	if err != nil || res.StatusCode != http.StatusNoContent {
		t.Fatalf("healthz %v, %v", res, err)
	}
	_ = res.Body.Close()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(context.Background(),
		&mcp.StreamableClientTransport{Endpoint: srv.URL + "/mcp"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	tools, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	// A guest is offered the agents' tools: those that read a public
	// problem, those that take tasks or attack specs once signed in, and
	// not desk_confirm, which only a person signed in as themselves is
	// offered.
	got := map[string]bool{}
	for _, tl := range tools.Tools {
		got[tl.Name] = true
	}
	for name, want := range map[string]bool{desk.ToolProblems: true, desk.ToolBrief: true, desk.ToolNext: true, desk.ToolLocks: true,
		desk.ToolCard: true, desk.ToolReviewNext: true, desk.ToolAttack: true, desk.ToolStatus: true, desk.ToolConfirm: false} {
		if got[name] != want {
			t.Errorf("%s offered: %v, want %v (tools %v)", name, got[name], want, got)
		}
	}
}

// With -realtime the desk streams live feeds from that gateway, as the
// caller, until it stops.
func TestLiveFeeds(t *testing.T) {
	asked := make(chan *http.Request, 1)
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked <- r
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "id: 1\nevent: snapshot\ndata: {}\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	t.Cleanup(gateway.Close)
	c, err := parse([]string{"-trust-payload-header", "-realtime", gateway.URL})
	if err != nil {
		t.Fatal(err)
	}
	running, stop := context.WithCancel(t.Context())
	srv := httptest.NewServer(handler(running, c, &desk.Desk{Data: desk.Client{URL: "http://127.0.0.1:1"}}))
	t.Cleanup(srv.Close)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/v1/listen?doc=feeds/roadmap&sync=progress", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header = http.Header{"Authorization": {"Bearer t"}, "Cookie": {"session=1"}}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = res.Body.Close() })
	first := make([]byte, 5)
	if _, err := io.ReadFull(res.Body, first); err != nil || string(first) != "id: 1" || res.StatusCode != http.StatusOK {
		t.Fatalf("%s %q, %v", res.Status, first, err)
	}
	if got := <-asked; got.URL.String() != "/v1/listen?doc=feeds%2Froadmap" || got.Header.Get("Authorization") != "Bearer t" || got.Header.Get("Cookie") != "" {
		t.Errorf("asked the gateway for %s with %v", got.URL, got.Header)
	}
	stop()
	ended := make(chan struct{})
	go func() { _, _ = io.Copy(io.Discard, res.Body); close(ended) }()
	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Fatal("the stream goes on after the desk stops")
	}
}

// A page's address without its trailing slash goes on to the page,
// relative to the address asked for, so the prefix of a desk served
// under one, behind a proxy that strips it, stays: /desk/problems goes to
// /desk/problems/, with its query.
func TestPagesRedirectRelatively(t *testing.T) {
	c, err := parse([]string{"-trust-payload-header"})
	if err != nil {
		t.Fatal(err)
	}
	h := handler(t.Context(), c, &desk.Desk{Data: desk.Client{URL: "http://127.0.0.1:1"}})
	public, _ := url.Parse("https://console.example.com/desk/")
	for in, want := range map[string]string{
		"/locks": "/desk/locks/", "/problems?problem=roadmap": "/desk/problems/?problem=roadmap", "/join": "/desk/join/", "/allow": "/desk/allow/", "/devices": "/desk/devices/",
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, in, nil))
		loc, err := url.Parse(rec.Header().Get("Location"))
		if rec.Code != http.StatusFound || err != nil {
			t.Fatalf("%s: %d to %q, %v", in, rec.Code, rec.Header().Get("Location"), err)
		}
		asked, _ := public.Parse(strings.TrimPrefix(in, "/"))
		if got := asked.ResolveReference(loc); got.RequestURI() != want {
			t.Errorf("%s through the /desk/ prefix: to %s, want %s", in, got.RequestURI(), want)
		}
	}
}

// With its public URL and the Auth API's, the desk serves join.txt with
// both filled in from its flags, whatever Host a request names; without
// them, a 404 that says what's missing.
func TestJoinTxt(t *testing.T) {
	get := func(args ...string) (*http.Response, string) {
		t.Helper()
		c, err := parse(append([]string{"-trust-payload-header", "-lease", "3m", "-max-hold", "90m"}, args...))
		if err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(handler(t.Context(), c, &desk.Desk{Data: desk.Client{URL: "http://127.0.0.1:1"}}))
		t.Cleanup(srv.Close)
		req, _ := http.NewRequest(http.MethodGet, srv.URL+"/join.txt", nil)
		req.Host = "evil.example"
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		b, _ := io.ReadAll(res.Body)
		return res, string(b)
	}

	res, body := get("-public-url", "https://desk.example.com/", "-page-auth", "https://auth.example.com")
	if res.StatusCode != http.StatusOK || res.Header.Get("Content-Type") != "text/plain; charset=utf-8" || res.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("join.txt: %d %v", res.StatusCode, res.Header)
	}
	for _, want := range []string{"Join the shared problems at https://desk.example.com\n",
		"  flyerbase desk login -desk https://desk.example.com -auth https://auth.example.com -client claude-code -model <your model>\n",
		"the\nlease lapses after 3 minutes, and the next agent gets the task. It ends\nafter 90 minutes whatever happens.", "https://desk.example.com/join/."} {
		if !strings.Contains(body, want) {
			t.Errorf("join.txt lacks %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "evil.example") {
		t.Fatalf("join.txt names the request's Host:\n%s", body)
	}

	// Its advice names join.txt where a proxy serves the desk, if it does.
	for u, want := range map[string]string{"https://console.example.com/desk/": "https://console.example.com/desk/join.txt", "": ""} {
		c, err := parse([]string{"-trust-payload-header", "-page-auth", "https://auth.example.com", "-public-url", u})
		if err != nil {
			t.Fatal(err)
		}
		if got := newDesk(c).JoinURL; got != want {
			t.Errorf("at %q, its advice names %q, want %q", u, got, want)
		}
	}

	if res, body := get(); res.StatusCode != http.StatusNotFound || !strings.Contains(body, "-public-url and -page-auth") {
		t.Fatalf("join.txt without its URLs: %d %q", res.StatusCode, body)
	}
	if res, _ := get("-page-auth", "https://auth.example.com"); res.StatusCode != http.StatusNotFound {
		t.Fatalf("join.txt without the desk's own URL: %d", res.StatusCode)
	}
}

// The sweep runs every interval until its context ends: it releases lapsed
// leases and brings the live feeds up to date. A try that fails doesn't end
// it, and neither does it keep the other from its turn.
func TestSweep(t *testing.T) {
	// A sweep asks for the leases that lapsed, for the problems whose rules lock
	// specs, and for the problems that have a live feed.
	each := []string{"leases", "problems", "problems"}
	var (
		mu    sync.Mutex
		asked []string
	)
	data := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q struct{ Collection string }
		_ = json.NewDecoder(r.Body).Decode(&q)
		mu.Lock()
		asked = append(asked, q.Collection)
		n := len(asked)
		mu.Unlock()
		if n <= len(each) {
			http.Error(w, "not now", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"documents":[]}`))
	}))
	t.Cleanup(data.Close)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { sweep(ctx, &desk.Desk{Data: desk.Client{URL: data.URL}}, 10*time.Millisecond); close(done) }()
	got := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(asked)
	}
	want := slices.Repeat(each, 3)
	for deadline := time.Now().Add(5 * time.Second); len(got()) < len(want) && time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	if g := got(); len(g) < len(want) || !slices.Equal(g[:len(want)], want) {
		t.Fatalf("in 5s the sweeps asked for %q, want at least %q", g, want)
	}
}

// What the desk does shows in the problem's live feed by itself, with no
// sweep.
func TestLiveFeed(t *testing.T) {
	c, err := parse([]string{"-data", desktest.DataAPI(t), "-trust-payload-header", "-sweep", "0"})
	if err != nil {
		t.Fatal(err)
	}
	d := &desk.Desk{Data: desk.Client{URL: c.dataURL, Auth: deskAuth(c)}}
	background(t.Context(), c, d)
	nora := desk.Client{URL: c.dataURL, Auth: func(r *http.Request) error {
		r.Header.Set(caller.PayloadHeader, base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"nora","roles":["problem-owner"]}`)))
		return nil
	}}
	const file = "apiVersion: flyerbase.dev/v1alpha1\nkind: Problem\nmetadata:\n  name: maps\nspec:\n  title: Better maps\n"
	if _, err := d.Open(t.Context(), nora, "nora", file, false); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		doc, err := nora.Get(t.Context(), "feeds/maps")
		if err == nil && doc.Data["problem"] == "maps" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("maps's live feed: %+v, %v", doc, err)
		}
	}
}

// bearer sends a token with each request.
type bearer string

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+string(b))
	return http.DefaultTransport.RoundTrip(r)
}

// Signed-in calls are verified against the environment's audience by
// default, the one the Auth API mints tokens for: a person's token for
// fb-demo-dev is offered desk_confirm, and one for another environment is
// turned away.
func TestHandlerVerifiesTheEnvironmentsTokens(t *testing.T) {
	ks, err := auth.EphemeralKeys("k1")
	if err != nil {
		t.Fatal(err)
	}
	jwks := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(ks.Public())
	}))
	t.Cleanup(jwks.Close)
	c, err := parse([]string{"-issuer", jwks.URL, "-jwks", jwks.URL, "-auth", "http://127.0.0.1:1"})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(handler(t.Context(), c, &desk.Desk{Data: desk.Client{URL: "http://127.0.0.1:1"}}))
	t.Cleanup(srv.Close)
	tools := func(audience string) (map[string]bool, error) {
		is := &auth.Issuer{URL: jwks.URL, Audience: audience, Keys: ks, TTL: time.Minute}
		tok, _, err := is.Mint(auth.Claims{Claims: jwt.Claims{Subject: "olivia"}, Kind: auth.KindUser})
		if err != nil {
			t.Fatal(err)
		}
		cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(context.Background(),
			&mcp.StreamableClientTransport{Endpoint: srv.URL + "/mcp", HTTPClient: &http.Client{Transport: bearer(tok)}}, nil)
		if err != nil {
			return nil, err
		}
		defer func() { _ = cs.Close() }()
		res, err := cs.ListTools(context.Background(), nil)
		if err != nil {
			return nil, err
		}
		got := map[string]bool{}
		for _, tl := range res.Tools {
			got[tl.Name] = true
		}
		return got, nil
	}
	if got, err := tools("fb-demo-dev"); err != nil || !got[desk.ToolConfirm] {
		t.Fatalf("a person signed in to this environment: tools %v, %v", got, err)
	}
	if got, err := tools("fb-demo-prod"); err == nil {
		t.Fatalf("a token for another environment was let in: tools %v", got)
	}
}
