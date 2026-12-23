package desk

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/sdk/go/flyerbase"
)

// asCaller are the headers a request carries as c, none for nil.
func asCaller(c *caller.Claims) http.Header {
	h := http.Header{}
	if c != nil {
		b, _ := json.Marshal(c)
		h.Set(dataapi.PayloadHeader, base64.RawURLEncoding.EncodeToString(b))
	}
	return h
}

// deskURL serves w's desk with its live feeds, from the gateway at gateway,
// until closing is done.
func (w *world) deskURL(closing context.Context, gateway string) string {
	w.t.Helper()
	s := &Server{Desk: w.desk, DataURL: w.url, Auth: caller.Authenticator{TrustPayloadHeader: true}, Version: "test"}
	if gateway != "" {
		u, err := url.Parse(gateway)
		if err != nil {
			w.t.Fatal(err)
		}
		s.RealtimeURL = u
	}
	mux := http.NewServeMux()
	mux.Handle("/mcp", s.Handler())
	mux.Handle("GET "+ListenPath, s.Listen(closing))
	srv := httptest.NewServer(mux)
	w.t.Cleanup(func() { srv.CloseClientConnections(); srv.Close() })
	return srv.URL
}

// Anyone follows a public problem's live feed at the desk's own address,
// with Flyerbase's SDK and without signing in, and a private problem's only
// if they may read the problem.
func TestListen(t *testing.T) {
	w := newWorld(t)
	desk := w.deskURL(context.Background(), w.url)
	listen := func(problem string, c *caller.Claims) func() (Feed, error) {
		l := flyerbase.New(desk, nil, flyerbase.WithHTTPClient(&http.Client{Transport: headerTransport{asCaller(c)}})).
			Collection("feeds").Doc(problem).Listen(context.Background())
		t.Cleanup(l.Close)
		return func() (Feed, error) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			v, err := l.Next(ctx)
			if err != nil || len(v.Docs) == 0 {
				return Feed{}, err
			}
			var f Feed
			return f, v.Docs[0].DataTo(&f)
		}
	}
	track := func(problem string) {
		t.Helper()
		if err := w.desk.Track(context.Background(), problem); err != nil {
			t.Fatal(err)
		}
	}
	is := func(who string, next func() (Feed, error), problem, task, state, from, by string) {
		t.Helper()
		f, err := next()
		if err != nil || f.Problem != problem {
			t.Fatalf("%s sees %+v, %v", who, f, err)
		}
		if got := f.Tasks[task]; got.State != state || got.From != from || got.By == nil || got.By.Holder != by {
			t.Fatalf("%s sees %s %+v (by %+v), want it %s, from %q, by %s", who, task, got, got.By, state, from, by)
		}
	}

	// A listener may come before the feed's first write.
	guest := listen("pub", nil)
	if f, err := guest(); err != nil || f.Problem != "" {
		t.Fatalf("before the feed is written a guest sees %+v, %v", f, err)
	}
	track("pub")
	is("a guest", guest, "pub", "pt1", StateOpen, "", "olivia")
	if _, err := w.desk.Next(context.Background(), Caller{Agent: "house"}, "pub"); err != nil {
		t.Fatal(err)
	}
	track("pub")
	is("a guest", guest, "pub", "pt1", StateLeased, StateOpen, "agent:house")

	// Nobody else sees a private problem's: not one who listened before it
	// was written, and not one who comes after.
	early, member := listen("p1", nil), listen("p1", &caller.Claims{Sub: "alice"})
	for who, next := range map[string]func() (Feed, error){"a guest": early, "a member": member} {
		if f, err := next(); err != nil || f.Problem != "" {
			t.Fatalf("before the feed is written %s sees %+v, %v", who, f, err)
		}
	}
	seen := make(chan Feed, 1)
	go func() {
		if f, err := early(); err == nil {
			seen <- f
		}
	}()
	track("p1")
	is("a member", member, "p1", "t1", StateOpen, "", "olivia")
	w.written("feeds/p1") // a new listener reads the projection
	for name, c := range map[string]*caller.Claims{"a guest": nil, "a stranger": {Sub: "mallory"}} {
		var refused *flyerbase.Error
		if f, err := listen("p1", c)(); !errors.As(err, &refused) || refused.Status != http.StatusForbidden {
			t.Errorf("%s of a private problem's feed gets %+v, %v", name, f, err)
		}
	}
	select {
	case f := <-seen:
		t.Errorf("a guest who listened early sees %+v", f)
	case <-time.After(300 * time.Millisecond):
	}
}

// raw opens a stream at the desk without the SDK, and returns the kind of
// each event as it comes, "" once the stream ended.
func raw(t *testing.T, u string, h http.Header) (*http.Response, func() string) {
	t.Helper()
	r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, u, nil)
	if err != nil {
		t.Fatal(err)
	}
	r.Header = h
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	lines := bufio.NewScanner(resp.Body)
	return resp, func() string {
		for lines.Scan() {
			if kind, ok := strings.CutPrefix(lines.Text(), "event: "); ok {
				return kind
			}
		}
		return ""
	}
}

// The desk passes on a feed's stream as the gateway sends it, resumed where
// the client says it was, and ends it when the desk stops. It asks the
// gateway for nothing but a problem's feed.
func TestListenPassesOn(t *testing.T) {
	w := newWorld(t)
	if err := w.desk.Track(t.Context(), "pub"); err != nil {
		t.Fatal(err)
	}
	version := w.written("feeds/pub").Version
	closing, stop := context.WithCancel(t.Context())
	desk := w.deskURL(closing, w.url)
	feed := desk + "/" + liveAt("pub")

	resp, next := raw(t, feed, nil)
	if got := next(); resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "text/event-stream" || got != "snapshot" {
		t.Fatalf("%s %v, first %q", resp.Status, resp.Header, got)
	}
	since := strconv.FormatUint(version, 10)
	for how, c := range map[string]struct {
		u string
		h http.Header
	}{
		"the last event's id": {feed, http.Header{"Last-Event-Id": {since}}},
		"resumeAfter":         {feed + "&resumeAfter=" + since, nil},
	} {
		if _, next := raw(t, c.u, c.h); next() != "sync" {
			t.Errorf("a client that resumes with %s gets the feed anew", how)
		}
	}
	for _, q := range []string{"", "doc=tasks/pt1", "doc=feeds/", "doc=feeds/pub/tasks/pt1", "doc=problems/pub", "query={%22collection%22:%22feeds%22}",
		"doc=feeds/pub&query={%22collection%22:%22feeds%22}"} {
		if resp, _ := raw(t, desk+ListenPath+"?"+q, nil); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%q: %s", q, resp.Status)
		}
	}
	stop()
	if got := next(); got != "" {
		t.Errorf("a stream goes on with %q once the desk stops", got)
	}
}

// Without a gateway the desk has no live feed, and says so. With one that
// doesn't answer it says that.
func TestListenWithoutAGateway(t *testing.T) {
	w := newWorld(t)
	for _, c := range []struct {
		gateway, live string
		status        int
		says          string
	}{
		{"", "", http.StatusNotFound, "this desk has no live feed"},
		{"http://127.0.0.1:1", "v1/listen?doc=feeds%2Fpub", http.StatusBadGateway, "isn't answering"},
	} {
		desk := w.deskURL(t.Context(), c.gateway)
		var st Status
		must(t, connect(t, desk+"/mcp", nil), ToolStatus, ProblemIn{Problem: "pub"}, &st)
		if st.Live != c.live {
			t.Errorf("gateway %q: the status feed says to listen at %q, want %q", c.gateway, st.Live, c.live)
		}
		resp, _ := raw(t, desk+"/"+liveAt("pub"), nil)
		if b, _ := io.ReadAll(resp.Body); resp.StatusCode != c.status || !strings.Contains(string(b), c.says) {
			t.Errorf("gateway %q: %s %s", c.gateway, resp.Status, b)
		}
	}
}
