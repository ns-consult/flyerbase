package boards

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/repos"
)

// project stands in for one project's board environment: its keys, and what
// asked for its data with which token.
type project struct {
	issuer *auth.Issuer
	asked  int
}

func (p *project) token(t *testing.T, kind string, roles ...string) string {
	t.Helper()
	tok, _, err := p.issuer.Mint(auth.Claims{Claims: jwt.Claims{Subject: "x"}, Kind: kind, Roles: roles})
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func world(t *testing.T) (string, map[string]*project) {
	t.Helper()
	ps := map[string]*project{}
	for _, name := range []string{"shop", "rival"} {
		keys, err := auth.EphemeralKeys("k")
		if err != nil {
			t.Fatal(err)
		}
		ps[name] = &project{issuer: &auth.Issuer{URL: "https://" + name + "--board.apps.example/auth", Audience: "fb-" + name + "-board", Keys: keys, TTL: time.Minute}}
	}
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := ps[strings.TrimSuffix(r.Host, "--board.apps.example")]
		if p == nil {
			http.NotFound(w, r)
			return
		}
		if r.URL.Path == "/auth/.well-known/jwks.json" {
			_ = json.NewEncoder(w).Encode(p.issuer.Keys.Public())
			return
		}
		p.asked++
		http.Error(w, `{"error":"no"}`, http.StatusForbidden)
	}))
	t.Cleanup(front.Close)
	u, _ := url.Parse(front.URL)
	h, err := (&Server{Front: u, Domain: "apps.example", Env: "board", Issuer: "https://{label}.apps.example/auth", Repos: &repos.Store{Dir: t.TempDir()}}).Handler()
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv.URL, ps
}

func ask(t *testing.T, method, url, service, bearer string, in, out any) int {
	t.Helper()
	b, _ := json.Marshal(in)
	req, _ := http.NewRequest(method, url, bytes.NewReader(b))
	req.Header.Set(ServiceHeader, service)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	if out != nil && res.StatusCode == 200 {
		if err := json.NewDecoder(res.Body).Decode(out); err != nil {
			t.Fatal(err)
		}
	}
	return res.StatusCode
}

// One project's tokens open nothing of another's, whatever they are.
func TestProjectsApart(t *testing.T) {
	at, ps := world(t)
	good, rivals := ps["shop"].token(t, "workload", Role), ps["rival"].token(t, "workload", Role)
	calls := map[string]string{"/files": "GET", "/bundle": "GET", "/merge": "POST", "/land": "POST", "/beta": "POST", "/release": "POST", "/releases": "GET", "/mcp": "POST", "": "PUT"}
	for path, method := range calls {
		for name, tok := range map[string]string{"nobody": "", "another project's service": rivals, "a person": ps["shop"].token(t, "user", Role),
			"an agent": ps["shop"].token(t, "agent", Role), "a service without the role": ps["shop"].token(t, "workload", "desk")} {
			if got := ask(t, method, at+"/boards/shop"+path, tok, "", map[string]any{}, nil); got != 401 && got != 403 {
				t.Errorf("%s %s by %s: %d", method, path, name, got)
			}
		}
	}
	if got := ask(t, "DELETE", at+"/boards/shop", rivals, "", nil, nil); got != 401 {
		t.Errorf("another project's service deletes it: %d", got)
	}
	var m repos.Merged
	if got := ask(t, "POST", at+"/boards/shop/merge", good, "", repos.Change{Files: map[string][]byte{"a": []byte("1")}}, &m); got != 200 || m.Commit == "" {
		t.Fatalf("merge: %d %+v", got, m)
	}
	if got := ask(t, "POST", at+"/boards/shop/land", good, "", LandIn{On: m.On, Commit: m.Commit}, nil); got != 200 {
		t.Fatalf("land: %d", got)
	}
	var f FilesOut
	if ask(t, "GET", at+"/boards/shop/files", good, "", nil, &f); f.Commit != m.Commit || string(f.Files["a"]) != "1" {
		t.Fatalf("%+v", f)
	}
	f = FilesOut{}
	if got := ask(t, "GET", at+"/boards/rival/files", rivals, "", nil, &f); got != 200 || f.Commit != "" || len(f.Files) != 0 {
		t.Fatalf("the rival has %+v", f)
	}
	// A right service with another project's person.
	if got := ask(t, "POST", at+"/boards/shop/mcp", good, ps["rival"].token(t, "user"), map[string]any{}, nil); got != 401 {
		t.Errorf("another project's person: %d", got)
	}
	if got := ask(t, "POST", at+"/boards/shop/land", good, ps["rival"].token(t, "user"), LandIn{Task: "x"}, nil); got != 401 {
		t.Errorf("another project's person finishes an item: %d", got)
	}
	if got := ask(t, "POST", at+"/boards/shop/release", good, ps["rival"].token(t, "user"), ReleaseIn{Commit: m.Commit}, nil); got != 401 {
		t.Errorf("another project's person releases: %d", got)
	}
	if got := ask(t, "POST", at+"/boards/shop/release", good, ps["shop"].token(t, "agent"), ReleaseIn{Commit: m.Commit}, nil); got != 403 {
		t.Errorf("an agent releases: %d", got)
	}
	for _, name := range []string{"Shop", "shop--board", "..%2frival", "shop.git"} {
		if got := ask(t, "GET", at+"/boards/"+name+"/files", good, "", nil, nil); got != 404 {
			t.Errorf("board %s: %d", name, got)
		}
	}
	if ps["rival"].asked != 0 {
		t.Error("the rival's data was asked for")
	}
}

func TestPages(t *testing.T) {
	at, _ := world(t)
	for path, want := range map[string]string{"/app.json": "board-0.cedar", "/boards/shop/problems/": "graph.js", "/boards/shop/shared/common.js": "use strict"} {
		res, err := http.Get(at + path)
		if err != nil {
			t.Fatal(err)
		}
		var b bytes.Buffer
		_, _ = b.ReadFrom(res.Body)
		_ = res.Body.Close()
		if res.StatusCode != 200 || !strings.Contains(b.String(), want) {
			t.Errorf("%s: %d %.200s", path, res.StatusCode, b.String())
		}
	}
}
