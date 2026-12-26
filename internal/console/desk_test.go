package console

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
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
		"/desk/allow/":              "GET /allow/ ",
		"/desk/allowed/0a?state":    "GET /allowed/0a?state ",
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
	for _, path := range []string{"/desk/metrics", "/desk/healthz", "/desk/x", "/desk/problems/../metrics", "/desk/%6detrics", "/desk/allowed/", "/desk/allowed/x/../../metrics"} {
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
	// So does what a person leaves for their agent at /allow/, and nothing else there.
	if res, body := deskDo(t, "POST", base+"/desk/allowed/0a", "{}", map[string]string{"Authorization": "Bearer t2"}); res.StatusCode != 200 || body != "POST /allowed/0a {}" || seen.Get("Authorization") != "Bearer t2" {
		t.Errorf("POST /desk/allowed/0a: %d %q", res.StatusCode, body)
	}
	for _, method := range []string{"PUT", "DELETE"} {
		if res, _ := deskDo(t, method, base+"/desk/allowed/0a", "", nil); res.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s /desk/allowed/0a: %d", method, res.StatusCode)
		}
	}
}

// One address can't take the desk from the others, whatever it claims in
// X-Forwarded-For, and callers behind one shared private hop aren't
// counted as one.
func TestDeskLimit(t *testing.T) {
	base, _ := deskFixture(t)
	call := func(xff string) int {
		res, _ := deskDo(t, "POST", base+"/desk/mcp", "{}", map[string]string{"X-Forwarded-For": xff, "Origin": "https://example.com"})
		if o := res.Header.Get("Access-Control-Allow-Origin"); o != "" {
			t.Errorf("another site may read /mcp: %q", o)
		}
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
	if res, _ := deskDo(t, "GET", base+"/desk/allowed/0a", "", map[string]string{"X-Forwarded-For": "203.0.113.7"}); res.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("looking for a sign-in counts as a call too: %d, want 429", res.StatusCode)
	}
	// Opening a live feed counts as a call. Another site's page may read its
	// answer, a refusal too, but not with credentials.
	listen := func(xff string) int {
		res, _ := deskDo(t, "GET", base+"/desk/v1/listen?doc=feeds/x", "", map[string]string{"X-Forwarded-For": xff, "Origin": "https://example.com"})
		if o, c := res.Header.Values("Access-Control-Allow-Origin"), res.Header.Get("Access-Control-Allow-Credentials"); len(o) != 1 || o[0] != "*" || c != "" {
			t.Errorf("a live feed answered %d with origins %q, credentials %q", res.StatusCode, o, c)
		}
		return res.StatusCode
	}
	if c := listen("203.0.113.7"); c != http.StatusTooManyRequests {
		t.Fatalf("a live feed over the limit: %d, want 429", c)
	}
	if c := listen("203.0.113.8"); c != 200 {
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

// The desk's live feeds pass through as they come, a limited number to an
// address and in all, and end when the console stops.
func TestDeskLiveFeeds(t *testing.T) {
	asked := make(chan string, 1)
	desk := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case asked <- r.URL.RequestURI() + " after " + r.Header.Get("Last-Event-ID"):
		default:
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: snapshot\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	t.Cleanup(desk.Close)
	u, err := url.Parse(desk.URL)
	if err != nil {
		t.Fatal(err)
	}
	stopping := make(chan struct{})
	var asks atomic.Int64
	later := func() time.Time { return time.Unix(asks.Add(1), 0) } // so that no caller calls too often
	srv := httptest.NewServer((&Server{Desk: u, Stopping: stopping, Now: later}).Handler())
	t.Cleanup(srv.Close)
	// open opens a feed as a caller at an address, and returns its answer
	// once the first event is there.
	open := func(from string) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/desk/v1/listen?doc=feeds/roadmap", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Forwarded-For", from)
		req.Header.Set("Last-Event-ID", "7")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = res.Body.Close() })
		if res.StatusCode == http.StatusOK {
			first := make([]byte, len("event: snapshot\n\n"))
			if _, err := io.ReadFull(res.Body, first); err != nil || string(first) != "event: snapshot\n\n" {
				t.Fatalf("%q, %v", first, err)
			}
		}
		return res
	}
	var feeds []*http.Response
	for i := range deskStreams {
		feeds = append(feeds, open("203.0.113.7"))
		if s := feeds[i].StatusCode; s != http.StatusOK {
			t.Fatalf("feed %d: %d", i, s)
		}
	}
	if got := <-asked; got != "/v1/listen?doc=feeds/roadmap after 7" {
		t.Errorf("the desk was asked for %s", got)
	}
	if res := open("203.0.113.7"); res.StatusCode != http.StatusTooManyRequests || res.Header.Get("Retry-After") == "" {
		t.Errorf("one feed too many: %d", res.StatusCode)
	}
	if res := open("203.0.113.8"); res.StatusCode != http.StatusOK {
		t.Errorf("another address: %d", res.StatusCode)
	}
	// Closing one makes room for another.
	_ = feeds[0].Body.Close()
	for deadline := time.Now().Add(10 * time.Second); open("203.0.113.7").StatusCode != http.StatusOK; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("a feed that ended still counts")
		}
	}
	if res, _ := deskDo(t, "GET", srv.URL+"/desk/v1/connect", "", nil); res.StatusCode != http.StatusNotFound {
		t.Errorf("another path of the gateway's: %d", res.StatusCode)
	}

	close(stopping)
	ended := make(chan struct{})
	go func() { _, _ = io.Copy(io.Discard, feeds[1].Body); close(ended) }()
	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Fatal("a feed goes on after the console stops")
	}
}

// In all, no more feeds are open than the desk and the gateway hold.
func TestDeskStreamLimit(t *testing.T) {
	l := &streamLimit{from: map[netip.Addr]int{}}
	from := func(addr string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/v1/listen", nil)
		r.Header.Set("X-Forwarded-For", addr)
		return r
	}
	var leave []func()
	for i := range deskAllStreams {
		// A hop that many callers share isn't counted as one of them.
		out, ok := l.enter(from("10.0.0.4"))
		if !ok {
			t.Fatalf("stream %d refused", i)
		}
		leave = append(leave, out)
	}
	if _, ok := l.enter(from("203.0.113.7")); ok {
		t.Fatal("more streams than all may have")
	}
	leave[0]()
	out, ok := l.enter(from("203.0.113.7"))
	if !ok {
		t.Fatal("no room after one ended")
	}
	out()
	if len(l.from) != 0 || l.all != deskAllStreams-1 {
		t.Errorf("%d streams open, by %v", l.all, l.from)
	}
}
