package console

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// deskFixture is a console with a stand-in desk that echoes what reached it.
func deskFixture(t *testing.T) (console string, seen *http.Header) {
	t.Helper()
	seen = &http.Header{}
	desk := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*seen = r.Header.Clone()
		if r.URL.Path == "/problems" {
			w.Header().Set("Location", "problems/")
			w.WriteHeader(http.StatusFound)
			return
		}
		w.Header().Set("Content-Security-Policy", "desk-policy")
		b, _ := io.ReadAll(r.Body)
		_, _ = io.WriteString(w, r.Method+" "+r.URL.RequestURI()+" "+string(b))
	}))
	t.Cleanup(desk.Close)
	u, err := url.Parse(desk.URL)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)
	s := &Server{Desk: u, Now: func() time.Time { return now }}
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	return srv.URL, seen
}

func deskDo(t *testing.T, method, url, body string, h map[string]string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range h {
		req.Header.Set(k, v)
	}
	res, err := (&http.Transport{}).RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	b, _ := io.ReadAll(res.Body)
	return res, string(b)
}

// The desk's public paths pass through with the prefix stripped; its
// metrics and anything else don't.
func TestDeskPaths(t *testing.T) {
	base, seen := deskFixture(t)
	for path, want := range map[string]string{
		"/desk/problems/?problem=x": "GET /problems/?problem=x ",
		"/desk/locks/":              "GET /locks/ ",
		"/desk/shared/config.json":  "GET /shared/config.json ",
		"/desk/join.txt":            "GET /join.txt ",
	} {
		res, body := deskDo(t, "GET", base+path, "", nil)
		if res.StatusCode != 200 || body != want {
			t.Errorf("GET %s: %d %q, want %q", path, res.StatusCode, body, want)
		}
		if got := res.Header.Values("Content-Security-Policy"); len(got) != 1 || got[0] != "desk-policy" {
			t.Errorf("GET %s: policy %q, want only the desk's own", path, got)
		}
	}
	for _, path := range []string{"/desk/metrics", "/desk/healthz", "/desk/x", "/desk/problems/../metrics", "/desk/%6detrics"} {
		if res, body := deskDo(t, "GET", base+path, "", nil); res.StatusCode == 200 {
			t.Errorf("GET %s: 200 %q, want it refused", path, body)
		}
	}
	for path, want := range map[string]string{"/desk": "/desk/", "/desk/": "/desk/problems/", "/desk/problems": "problems/"} {
		if res, _ := deskDo(t, "GET", base+path, "", nil); res.Header.Get("Location") != want {
			t.Errorf("GET %s went to %q, want %q", path, res.Header.Get("Location"), want)
		}
	}
	res, body := deskDo(t, "POST", base+"/desk/mcp", `{"a":1}`, map[string]string{
		"Authorization": "Bearer t", "Cookie": "fb_site=secret", "X-Jwt-Payload": "forged"})
	if res.StatusCode != 200 || body != `POST /mcp {"a":1}` {
		t.Fatalf("POST /desk/mcp: %d %q", res.StatusCode, body)
	}
	if seen.Get("Authorization") != "Bearer t" {
		t.Error("the caller's token didn't reach the desk")
	}
	if seen.Get("Cookie") != "" || seen.Get("X-Jwt-Payload") != "" {
		t.Errorf("the desk got the console's cookie or unverified claims: %v", *seen)
	}
}

// One address can't take the desk from the others, whatever it claims in
// X-Forwarded-For, and callers behind one shared private hop aren't
// counted as one.
func TestDeskLimit(t *testing.T) {
	base, _ := deskFixture(t)
	call := func(xff string) int {
		res, _ := deskDo(t, "POST", base+"/desk/mcp", "{}", map[string]string{"X-Forwarded-For": xff})
		return res.StatusCode
	}
	for i := range deskBurst {
		if c := call("198.51.100.1, 203.0.113.7"); c != 200 {
			t.Fatalf("call %d: %d", i, c)
		}
	}
	if c := call("192.0.2.200, 203.0.113.7"); c != http.StatusTooManyRequests {
		t.Fatalf("over the limit: %d, want 429", c)
	}
	if c := call("203.0.113.8"); c != 200 {
		t.Fatalf("another address: %d", c)
	}
	for i := deskBurst + 1; i < deskAllBurst; i++ {
		if c := call("10.0.0.4"); c != 200 {
			t.Fatalf("shared hop, call %d: %d", i, c)
		}
	}
	if c := call("10.0.0.4"); c != http.StatusTooManyRequests {
		t.Fatalf("over the total: %d, want 429", c)
	}
}

func TestNoDesk(t *testing.T) {
	srv := httptest.NewServer((&Server{}).Handler())
	defer srv.Close()
	if res, _ := deskDo(t, "GET", srv.URL+"/desk/problems/", "", nil); res.StatusCode != http.StatusNotFound {
		t.Fatalf("%d, want 404 without a desk", res.StatusCode)
	}
}
