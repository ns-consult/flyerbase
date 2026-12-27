package console

import (
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/siteauth/siteauthtest"
)

type goatFake struct {
	mu   sync.Mutex
	hits []*http.Request
	asks []*http.Request
}

func (g *goatFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if r.URL.Path == "/count" {
		g.hits = append(g.hits, r)
		return
	}
	g.asks = append(g.asks, r)
	if r.Header.Get("Authorization") != "Bearer secret-token" || r.Host != "site.example" {
		http.Error(w, "no", http.StatusUnauthorized)
		return
	}
	q := r.URL.Query()
	visit := q.Get("include_paths") == visitPath && q.Get("path_by_name") == "true"
	body := `{"error":"unexpected"}`
	switch what := strings.TrimPrefix(r.URL.Path, "/api/v0/stats/"); {
	case what == "total" && q.Get("start") == "2026-12-21T00:00:00Z" && q.Get("end") == "2026-12-27T23:59:59Z":
		body = `{"total":9,"total_events":5,"stats":[{"day":"2026-12-26","daily":2},{"day":"2026-12-27","daily":7}]}`
	case what == "total" && q.Get("end") != "2026-12-27T23:59:59Z":
		body = `{}`
	case what == "hits" && visit:
		body = `{"hits":[{"path":"visit","count":1}]}`
	case what == "hits" && q.Get("include_paths") == "visit,city" && q.Get("path_by_name") == "true":
		body = `{"hits":[{"path":"visit","count":3,"stats":[{"day":"2026-12-26","daily":1},{"day":"2026-12-27","daily":2}]},
			{"path":"city","count":2,"stats":[{"day":"2026-12-27","daily":2}]}]}`
	case what == "toprefs" && q.Get("include_paths") == cityPath && q.Get("path_by_name") == "true":
		body = `{"stats":[{"id":"x","name":"Austin,%20Texas,%20United%20States","count":2}]}`
	case what == "hits" && q.Get("exclude_paths") == "visit,city" && q.Get("path_by_name") == "true":
		body = `{"hits":[{"path":"/docs","title":"Docs","count":4},{"path":"/","count":2},{"path":"/old","count":0}]}`
	case what == "toprefs" && visit:
		body = `{"stats":[{"id":"Hacker News","name":"Hacker News","count":2},{"id":"","name":"","count":1}]}`
	case what == "locations" && visit:
		body = `{"stats":[{"id":"US","name":"United States","count":2},{"id":"","name":"","count":1}]}`
	case what == "browsers" && visit:
		body = `{"stats":[{"id":"Firefox","name":"Firefox","count":3}]}`
	case what == "sizes" && visit:
		body = `{"stats":[{"id":"phone","name":"","count":1},{"id":"tablet","name":"","count":0},{"id":"desktop","name":"","count":2}]}`
	default:
		w.WriteHeader(http.StatusTeapot)
	}
	_, _ = io.WriteString(w, body)
}

func goatVisits(t *testing.T) (*Visits, *goatFake) {
	t.Helper()
	g := &goatFake{}
	srv := httptest.NewServer(g)
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return &Visits{URL: u, Site: "site.example", Token: "secret-token"}, g
}

// A page view reaches GoatCounter as one page and one visit, with the
// address cut short and nothing else of the visitor's request.
func TestCountPageView(t *testing.T) {
	v, g := goatVisits(t)
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	srv := httptest.NewServer((&Server{Visits: v, Now: func() time.Time { return now }}).Handler())
	t.Cleanup(srv.Close)

	page := "/count?p=/docs/&t=Docs&s=1440&r=" + url.QueryEscape("https://news.example/item") + "&b=1&ip=9.9.9.9&session=x"
	h := map[string]string{"Origin": "https://www.site.example", "User-Agent": "Browser/1", "X-Forwarded-For": "1.1.1.1, 203.0.113.77",
		"Cookie": "fb_site=owner", "Authorization": "Bearer mine", "Cf-Connecting-Ip": "9.9.9.9", "Referer": "https://site.example/docs/?code=1"}
	if res, body := deskDo(t, http.MethodPost, srv.URL+page, "", h); res.StatusCode != http.StatusNoContent {
		t.Fatalf("count: %d %s", res.StatusCode, body)
	}
	if len(g.hits) != 2 {
		t.Fatalf("GoatCounter got %d requests, want a page and a visit", len(g.hits))
	}
	for i, want := range []string{"p=%2Fdocs%2F&r=https%3A%2F%2Fnews.example%2Fitem&s=1440&t=Docs",
		"e=true&p=visit&r=https%3A%2F%2Fnews.example%2Fitem&s=1440&t=Visitors"} {
		r := g.hits[i]
		if r.URL.RawQuery != want || r.Host != "site.example" || r.UserAgent() != "Browser/1" {
			t.Errorf("hit %d: %s host %s agent %s", i, r.URL.RawQuery, r.Host, r.UserAgent())
		}
		if got := r.Header.Get("X-Forwarded-For"); got != "203.0.113.0" {
			t.Errorf("hit %d: address %q, want the network of the last one", i, got)
		}
		for _, k := range []string{"Cookie", "Authorization", "Cf-Connecting-Ip", "Referer", "Origin"} {
			if r.Header.Get(k) != "" {
				t.Errorf("hit %d: %s was passed on", i, k)
			}
		}
	}

	// A node's own address says nothing about the visitor.
	h["X-Forwarded-For"] = "10.0.0.4"
	deskDo(t, http.MethodPost, srv.URL+page, "", h)
	if got := g.hits[2].Header.Get("X-Forwarded-For"); got != "" {
		t.Errorf("a private address was passed on: %q", got)
	}
}

func TestCountRefuses(t *testing.T) {
	v, g := goatVisits(t)
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	srv := httptest.NewServer((&Server{Visits: v, Now: func() time.Time { return now }}).Handler())
	t.Cleanup(srv.Close)
	own := map[string]string{"Origin": "https://site.example", "X-Forwarded-For": "203.0.113.77"}
	for _, c := range []struct {
		name, method, path string
		h                  map[string]string
		want               int
	}{
		{"no origin", http.MethodPost, "/count?p=/", nil, http.StatusForbidden},
		{"another site", http.MethodPost, "/count?p=/", map[string]string{"Origin": "https://evil.example"}, http.StatusForbidden},
		{"a lookalike", http.MethodPost, "/count?p=/", map[string]string{"Origin": "https://site.example.evil.example"}, http.StatusForbidden},
		{"no path", http.MethodPost, "/count", own, http.StatusBadRequest},
		{"an event of its own", http.MethodPost, "/count?p=visit&e=true", own, http.StatusBadRequest},
		{"too long", http.MethodPost, "/count?p=/" + strings.Repeat("a", visitsQuery), own, http.StatusBadRequest},
		{"GoatCounter's own pages", http.MethodGet, "/count/api/v0/stats/total", own, http.StatusNotFound},
	} {
		if res, _ := deskDo(t, c.method, srv.URL+c.path, "", c.h); res.StatusCode != c.want {
			t.Errorf("%s: %d, want %d", c.name, res.StatusCode, c.want)
		}
	}
	if len(g.hits)+len(g.asks) != 0 {
		t.Errorf("GoatCounter was asked %d times", len(g.hits)+len(g.asks))
	}
	limited := 0
	for range deskBurst + 5 {
		if res, _ := deskDo(t, http.MethodPost, srv.URL+"/count?p=/", "", own); res.StatusCode == http.StatusTooManyRequests {
			limited++
		}
	}
	if limited != 5 {
		t.Errorf("%d page views over the limit were refused, want 5", limited)
	}
}

func TestCoarse(t *testing.T) {
	for in, want := range map[string]string{"203.0.113.77": "203.0.113.0", "2001:db8:1:2::": "2001:db8:1::"} {
		if got := coarse(netip.MustParseAddr(in)).String(); got != want {
			t.Errorf("coarse(%s) = %s, want %s", in, got, want)
		}
	}
}

// Only the signed-in owner sees the numbers, and learns that they exist.
func TestVisitsAreTheOwners(t *testing.T) {
	f, iss, u := publicFixture(t)
	v, g := goatVisits(t)
	f.s.Visits = v
	// publicFixture's handler was made before Visits was set.
	srv := httptest.NewServer(f.s.Handler())
	t.Cleanup(srv.Close)

	res, body := deskDo(t, http.MethodGet, srv.URL+"/api/admin/visits?days=7", "", nil)
	if res.StatusCode != http.StatusForbidden || strings.Contains(body, "visitors") {
		t.Errorf("a visitor got %d %s", res.StatusCode, body)
	}
	if len(g.asks) != 0 {
		t.Error("a visitor's request reached GoatCounter")
	}
	var o Overview
	getAs(t, http.DefaultClient, srv.URL+"/api/overview", &o)
	if o.Visits {
		t.Error("a visitor is told of the admin page")
	}

	iss.As("owner@example.com", true)
	owner, _ := siteauthtest.SignIn(t, u)
	mine, _ := url.Parse(srv.URL)
	from, _ := url.Parse(u)
	jar, _ := cookiejar.New(nil)
	jar.SetCookies(mine, owner.Jar.Cookies(from))
	c := &http.Client{Jar: jar}
	getAs(t, c, srv.URL+"/api/overview", &o)
	if !o.Visits {
		t.Error("the owner is not offered the admin page")
	}
	var got VisitsView
	getAs(t, c, srv.URL+"/api/admin/visits?days=7", &got)
	if got.Site == "" {
		t.Errorf("the owner got %+v", got)
	}
}

func TestVisitsView(t *testing.T) {
	v, _ := goatVisits(t)
	v.Cities = &Cities{}
	got, err := v.View(t.Context(), time.Date(2026, 12, 27, 23, 0, 0, 0, time.UTC), 7)
	if err != nil {
		t.Fatal(err)
	}
	if got.Visitors != 3 || got.Pages != 4 || got.Before != 1 || len(got.Daily) != 7 {
		t.Errorf("totals: %+v", got)
	}
	if d := got.Daily[6]; d != (VisitDay{Day: "2026-12-27", Visitors: 2, Pages: 3}) {
		t.Errorf("today: %+v", d)
	}
	if d := got.Daily[0]; d != (VisitDay{Day: "2026-12-21"}) {
		t.Errorf("a day without visitors: %+v", d)
	}
	if len(got.Top) != 2 || got.Top[0] != (VisitCount{Name: "/docs", Title: "Docs", Count: 4}) {
		t.Errorf("pages: %+v", got.Top)
	}
	if got.Referrer[1].Name != "Typed in, or not said" || got.Country[1].Name != "Unknown" || len(got.Screen) != 2 || got.Screen[0].Name != "Phone" {
		t.Errorf("lists: %+v", got)
	}
	if len(got.City) != 1 || got.City[0] != (VisitCount{Name: "Austin, Texas, United States", Count: 2}) {
		t.Errorf("cities: %+v", got.City)
	}
	v.Token = "wrong"
	if _, err := v.View(t.Context(), time.Now(), 7); err == nil {
		t.Error("a refused read is not an error")
	}
}
