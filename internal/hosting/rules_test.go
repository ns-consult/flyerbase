package hosting

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func TestGlobs(t *testing.T) {
	for _, c := range []struct {
		glob string
		yes  []string
		no   []string
	}{
		{"**", []string{"/", "/a", "/a/b/c.html"}, nil},
		{"/blog/**", []string{"/blog", "/blog/", "/blog/2026/post"}, []string{"/blogs", "/x/blog"}},
		{"**/*.{js,css}", []string{"/app.js", "/a/b/site.css"}, []string{"/app.json", "/app.js/x"}},
		{"**/*.@(jpg|png)", []string{"/a/b.png", "/c.jpg"}, []string{"/d.gif"}},
		{"/docs/*", []string{"/docs/a"}, []string{"/docs/a/b", "/docs"}},
		{"/img/?.png", []string{"/img/a.png"}, []string{"/img/ab.png"}},
		{"old/:slug", []string{"/old/x"}, []string{"/old/x/y"}},
		{"/a/**/z", []string{"/a/z", "/a/b/c/z"}, []string{"/a/b/c"}},
	} {
		expr, err := globToRegexp(c.glob)
		if err != nil {
			t.Fatalf("%s: %v", c.glob, err)
		}
		re, err := (Pattern{Source: c.glob}).compile()
		if err != nil {
			t.Fatalf("%s (%s): %v", c.glob, expr, err)
		}
		for _, p := range c.yes {
			if !re.MatchString(p) {
				t.Errorf("%s (%s) should match %s", c.glob, expr, p)
			}
		}
		for _, p := range c.no {
			if re.MatchString(p) {
				t.Errorf("%s (%s) should not match %s", c.glob, expr, p)
			}
		}
	}
}

func TestParseConfig(t *testing.T) {
	firebase := `{"hosting": {"public": "dist", "ignore": ["**/.*"],
	  "redirects": [{"source": "/old/:slug*", "destination": "/new/:slug", "type": 302}],
	  "rewrites": [{"source": "/api/**", "function": "api"}, {"source": "**", "destination": "/index.html"}],
	  "headers": [{"source": "**/*.js", "headers": [{"key": "X-Frame-Options", "value": "DENY"}]}]}}`
	c, err := ParseConfig([]byte(firebase))
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Redirects) != 1 || len(c.Rewrites) != 2 || len(c.Headers) != 1 {
		t.Fatalf("parsed %+v", c)
	}
	for name, bad := range map[string]string{
		"unknown field":     `{"rewrite": []}`,
		"both targets":      `{"rewrites": [{"source": "**", "destination": "/a", "function": "f"}]}`,
		"no target":         `{"rewrites": [{"source": "**"}]}`,
		"relative dest":     `{"rewrites": [{"source": "**", "destination": "index.html"}]}`,
		"bad function name": `{"rewrites": [{"source": "**", "function": "My Fn"}]}`,
		"both patterns":     `{"redirects": [{"source": "/a", "regex": "/a", "destination": "/b"}]}`,
		"bad regex":         `{"redirects": [{"regex": "(", "destination": "/b"}]}`,
		"bad type":          `{"redirects": [{"source": "/a", "destination": "/b", "type": 307}]}`,
		"no destination":    `{"redirects": [{"source": "/a"}]}`,
		"unclosed brace":    `{"headers": [{"source": "*.{js", "headers": [{"key": "A", "value": "b"}]}]}`,
		"content-length":    `{"headers": [{"source": "**", "headers": [{"key": "Content-Length", "value": "1"}]}]}`,
		"header injection":  `{"headers": [{"source": "**", "headers": [{"key": "A", "value": "b\r\nC: d"}]}]}`,
		"unknown hosting":   `{"hosting": {"i18n": {"root": "/x"}}}`,
	} {
		if _, err := ParseConfig([]byte(bad)); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestServerRules(t *testing.T) {
	e, _ := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	fn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		w.Header().Set("X-Fn", "api")
		_, _ = io.WriteString(w, r.Method+" "+r.URL.RequestURI()+" "+string(b)+" "+r.Header.Get("X-Forwarded-Host"))
	}))
	defer fn.Close()

	cfg, err := ParseConfig([]byte(`{
	  "redirects": [
	    {"source": "/old/:slug*", "destination": "/new/:slug"},
	    {"regex": "/u/(?P<id>[0-9]+)", "destination": "https://example.org/users/:id", "type": 302},
	    {"source": "/about", "destination": "/team"}
	  ],
	  "rewrites": [
	    {"source": "/api/**", "function": "api"},
	    {"source": "/ghost/**", "function": "ghost"},
	    {"source": "/app/**", "destination": "/app.html"}
	  ],
	  "headers": [
	    {"source": "**/*.css", "headers": [{"key": "Cache-Control", "value": "max-age=31536000"}]},
	    {"source": "**", "headers": [{"key": "X-Frame-Options", "value": "DENY"}]}
	  ]}`))
	if err != nil {
		t.Fatal(err)
	}
	m, local, err := Scan(site(t, map[string]string{
		"index.html": "home", "about.html": "about", "app.html": "spa", "site.css": "body{}",
		"api/static.txt": "static wins",
	}))
	if err != nil {
		t.Fatal(err)
	}
	m.Config = cfg
	r1, _, err := e.Upload(ctx, "www", m, local)
	if err != nil {
		t.Fatal(err)
	}
	m.Config = nil
	r0, _, err := e.Upload(ctx, "www", m, local)
	if err != nil || r0 == r1 {
		t.Fatalf("config must change the release id: %s %s %v", r0, r1, err)
	}
	if _, err := e.Release(ctx, "www", "live", r1, origin); err != nil {
		t.Fatal(err)
	}

	s := &Server{Env: e, Hosts: map[string]Target{"www.example.com": {"www", "live"}},
		FunctionURL: func(name string) string {
			if name == "api" {
				return fn.URL
			}
			return "http://127.0.0.1:1"
		}}
	go func() { _ = s.Run(ctx) }()
	<-s.Ready()
	srv := httptest.NewServer(s)
	defer srv.Close()
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	do := func(method, p, body string) (*http.Response, string) {
		t.Helper()
		req, _ := http.NewRequest(method, srv.URL+p, strings.NewReader(body))
		req.Host = "www.example.com"
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		b, _ := io.ReadAll(res.Body)
		return res, string(b)
	}

	for _, c := range []struct {
		path, loc string
		code      int
	}{
		{"/old/a/b", "/new/a/b", 301},
		{"/u/42", "https://example.org/users/42", 302},
		{"/about", "/team", 301}, // redirects come before static files
	} {
		res, _ := do(http.MethodGet, c.path, "")
		if res.StatusCode != c.code || res.Header.Get("Location") != c.loc {
			t.Errorf("%s: %d %s", c.path, res.StatusCode, res.Header.Get("Location"))
		}
	}
	if res, body := do(http.MethodGet, "/app/settings/profile", ""); res.StatusCode != 200 || body != "spa" ||
		res.Header.Get("X-Frame-Options") != "DENY" {
		t.Errorf("SPA rewrite: %d %q %v", res.StatusCode, body, res.Header)
	}
	if res, body := do(http.MethodPost, "/api/items?x=1", "payload"); res.StatusCode != 200 ||
		body != "POST /api/items?x=1 payload www.example.com" || res.Header.Get("X-Fn") != "api" {
		t.Errorf("function rewrite: %d %q", res.StatusCode, body)
	}
	if _, body := do(http.MethodGet, "/api/static.txt", ""); body != "static wins" {
		t.Errorf("static before rewrite: %q", body)
	}
	if res, _ := do(http.MethodGet, "/ghost/x", ""); res.StatusCode != http.StatusBadGateway {
		t.Errorf("unreachable function: %d", res.StatusCode)
	}
	if res, _ := do(http.MethodPost, "/", "x"); res.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST to static: %d", res.StatusCode)
	}
	if res, _ := do(http.MethodGet, "/site.css", ""); res.Header.Get("Cache-Control") != "max-age=31536000" ||
		res.Header.Get("X-Frame-Options") != "DENY" {
		t.Errorf("headers: %v", res.Header)
	}

	// Rolling back to the release without a config drops the rules.
	if _, err := e.Release(ctx, "www", "live", r0, origin); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		res, body := do(http.MethodGet, "/about", "")
		if res.StatusCode == 200 && body == "about" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("after rollback /about: %d %q", res.StatusCode, body)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if res, _ := do(http.MethodGet, "/api/items", ""); res.StatusCode != http.StatusNotFound {
		t.Errorf("rewrite after rollback: %d", res.StatusCode)
	}
}

func TestRewritesTakeFirebasesFunctionNames(t *testing.T) {
	for given, want := range map[string]string{
		`"api"`:                        "api",
		`"place-order"`:                "place-order",
		`"placeOrder"`:                 "place-order",
		`"webhook-onPaid"`:             "webhook-on-paid",
		`"my_fn"`:                      "my-fn",
		`"My_Fn"`:                      "my-fn",
		`"getURLFor"`:                  "get-url-for",
		`"exportPDF"`:                  "export-pdf",
		`"v2Orders"`:                   "v2-orders",
		`{"functionId": "placeOrder"}`: "place-order",
		`{"functionId": "api", "region": "europe-west1", "pinTag": true}`:         "api",
		` { "pinTag": false, "region": ["us-central1"], "functionId": "onCall" }`: "on-call",
	} {
		site := `{"rewrites": [{"source": "/x", "destination": "/x.html"}, {"source": "/api/**", "function": ` + given + `}], "trailingSlash": false}`
		for _, raw := range []string{site, `{"hosting": ` + site + `}`} {
			c, err := ParseConfig([]byte(raw))
			if err != nil {
				t.Errorf("%s: %v", given, err)
				continue
			}
			if len(c.Rewrites) != 2 || c.Rewrites[0].Destination != "/x.html" || c.Rewrites[1].Function != want ||
				c.Rewrites[1].Source != "/api/**" || c.TrailingSlash == nil || *c.TrailingSlash {
				t.Errorf("%s: %+v", given, c)
			}
		}
	}
	for given, says := range map[string]string{
		`"Place Order"`:                              `"Place Order"`,
		`"place/order"`:                              `"place/order"`,
		`"` + strings.Repeat("aB", 25) + `"`:         "aBaB",
		`{}`:                                         "rewrites[0]: function: functionId is required",
		`{"functionId": "a b"}`:                      `"a b"`,
		`{"functionId": "api", "minScale": 1}`:       "minScale",
		`{"functionId": 7}`:                          "functionId",
		`{"region": "us-central1"}`:                  "functionId is required",
		`["api"]`:                                    "function",
		`{"functionId": "api"}, "run": {"a": 1}`:     "run",
		`{"functionId": "api"}, "destination": "/a"`: "exactly one",
	} {
		_, err := ParseConfig([]byte(`{"rewrites": [{"source": "**", "function": ` + given + `}]}`))
		if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), says) {
			t.Errorf("%s: %v, want it to say %s", given, err, says)
		}
	}
}

// The bridge kit names the resources, and its own test reads the same file.
func TestFunctionNamesAreTheBridgeKits(t *testing.T) {
	raw, err := os.ReadFile("testdata/function-names.json")
	if err != nil {
		t.Fatal(err)
	}
	var names map[string]string
	if err := json.Unmarshal(raw, &names); err != nil || len(names) == 0 {
		t.Fatalf("%d names: %v", len(names), err)
	}
	for given, want := range names {
		if got := functionName(given); got != want {
			t.Errorf("%s is %s, want %s", given, got, want)
		}
	}
	// A resource that is there by this name already.
	if got := functionName("a--b"); got != "a--b" {
		t.Errorf("a--b is %s", got)
	}
}
