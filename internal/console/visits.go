package console

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"
	"golang.org/x/time/rate"
)

// Visits is the counter of a public website's visitors (docs/console.md,
// "Website visitors"): a GoatCounter only the console can reach. The
// console passes page views on from the website's pages, which are on
// another host, and shows the numbers to its owners.
type Visits struct {
	// URL is GoatCounter's address inside the cluster.
	URL *url.URL
	// Site is the counted website's host, such as flyer-base.com. Its www.
	// host counts too, and no other.
	Site string
	// Token is a GoatCounter API token that may read statistics.
	Token string
	// Cities names the visitors' rough places; nil shows none.
	Cities *Cities
	// Client is for GoatCounter (nil: 5 s timeout).
	Client *http.Client
}

const (
	// visitPath is the event sent beside every page view. GoatCounter counts
	// a path once for each visitor in 8 hours, so its count is the visitors.
	visitPath = "visit"
	// cityPath is a second such event, with the visitor's city as its
	// referrer: GoatCounter itself knows countries and regions only.
	cityPath = "city"
	// GoatCounter takes a list with commas, and only the first of a
	// parameter that is repeated.
	bothEvents = visitPath + "," + cityPath
	// All page views together, apart from the desk's limits.
	visitsAllRate, visitsAllBurst = rate.Limit(50), 200
	// visitsQuery is the longest query a page view may have.
	visitsQuery = 4096
	visitsTop   = 10
)

func (v *Visits) client() *http.Client {
	if v.Client != nil {
		return v.Client
	}
	return &http.Client{Timeout: 5 * time.Second}
}

// from reports whether r was sent by one of the counted site's own pages.
func (v *Visits) from(r *http.Request) bool {
	u, err := url.Parse(r.Header.Get("Origin"))
	return err == nil && u.Scheme == "https" && strings.TrimPrefix(u.Host, "www.") == v.Site
}

// coarse cuts an address down to its network, /24 or for IPv6 /48: enough
// for the country and to tell most visitors apart, and nobody's own.
func coarse(a netip.Addr) netip.Addr {
	bits := 24
	if a.Is6() {
		bits = 48
	}
	p, _ := a.Prefix(bits)
	return p.Addr()
}

// clip cuts s to at most n bytes of whole characters.
func clip(s string, n int) string {
	if len(s) > n {
		s = s[:n]
	}
	return strings.ToValidUTF8(s, "")
}

// countHandler takes POST /count from the website's pages. It reads only
// the fields it knows and builds the request to GoatCounter itself, so no
// cookie, token or full address goes there.
func (s *Server) countHandler() http.Handler {
	limit := &callerLimit{now: s.now, all: rate.NewLimiter(visitsAllRate, visitsAllBurst)}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		q := r.URL.Query()
		path := q.Get("p")
		switch {
		case !s.Visits.from(r):
			http.Error(w, "not a page of the counted site", http.StatusForbidden)
			return
		case !strings.HasPrefix(path, "/") || len(r.URL.RawQuery) > visitsQuery:
			http.Error(w, "bad page view", http.StatusBadRequest)
			return
		case !limit.allow(r):
			w.Header().Set("Retry-After", "1")
			http.Error(w, "too many page views", http.StatusTooManyRequests)
			return
		}
		hit := url.Values{"t": {clip(q.Get("t"), 300)}, "p": {clip(path, 500)}}
		if ref := q.Get("r"); strings.HasPrefix(ref, "https://") || strings.HasPrefix(ref, "http://") {
			hit.Set("r", clip(ref, 500))
		}
		if width, err := strconv.Atoi(q.Get("s")); err == nil && width > 0 && width < 20000 {
			hit.Set("s", strconv.Itoa(width))
		}
		err := s.Visits.count(r, hit)
		if err == nil {
			hit.Set("p", visitPath)
			hit.Set("t", "Visitors")
			hit.Set("e", "true")
			err = s.Visits.count(r, hit)
		}
		if a, ok := clientAddr(r); ok && err == nil {
			if city := s.Visits.Cities.Name(coarse(a)); city != "" {
				hit.Set("p", cityPath)
				hit.Set("t", "Cities")
				hit.Set("r", city)
				err = s.Visits.count(r, hit)
			}
		}
		if err != nil {
			slog.Warn("visits: count", "err", err)
			http.Error(w, "the counter is not answering", http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

func (v *Visits) count(r *http.Request, hit url.Values) error {
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, v.URL.JoinPath("count").String()+"?"+hit.Encode(), nil)
	if err != nil {
		return err
	}
	req.Host = v.Site
	req.Header.Set("User-Agent", clip(r.UserAgent(), 500)) // the browser's name, and known bots
	if a, ok := clientAddr(r); ok {
		req.Header.Set("X-Forwarded-For", coarse(a).String())
	}
	return v.do(req, nil)
}

// do sends req and reads the JSON answer into out, if there is one.
func (v *Visits) do(req *http.Request, out any) error {
	resp, err := v.client().Do(req)
	if err != nil {
		var u *url.Error
		if errors.As(err, &u) { // its text has the whole query, a visitor's page view
			err = u.Err
		}
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	body := io.LimitReader(resp.Body, 8<<20)
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("goatcounter: %s", resp.Status)
	}
	if out == nil {
		_, _ = io.Copy(io.Discard, body)
		return nil
	}
	return json.NewDecoder(body).Decode(out)
}

// VisitDay is one UTC day.
type VisitDay struct {
	Day      string `json:"day"`
	Visitors int    `json:"visitors"`
	Pages    int    `json:"pages"`
}

// VisitCount is one line of a top list.
type VisitCount struct {
	Name  string `json:"name"`
	Title string `json:"title,omitempty"`
	Count int    `json:"count"`
}

// VisitsView is what the admin page shows of the website's visitors. A
// visitor is one browser in 8 hours; a page counts once for each of them.
type VisitsView struct {
	Site string `json:"site"`
	Days int    `json:"days"`
	// Visitors and Pages are for the days, Before for as many days earlier.
	Visitors int          `json:"visitors"`
	Pages    int          `json:"pages"`
	Before   int          `json:"before"`
	Daily    []VisitDay   `json:"daily"`
	Top      []VisitCount `json:"top"`
	Referrer []VisitCount `json:"referrers"`
	Country  []VisitCount `json:"countries"`
	// City is nil when the console looks no cities up.
	City    []VisitCount `json:"cities"`
	Browser []VisitCount `json:"browsers"`
	Screen  []VisitCount `json:"screens"`
}

type goatDays []struct {
	Day   string `json:"day"`
	Daily int    `json:"daily"`
}

type goatTotal struct {
	Total  int      `json:"total"`
	Events int      `json:"total_events"`
	Stats  goatDays `json:"stats"`
}

type goatHits struct {
	Hits []struct {
		Path  string   `json:"path"`
		Title string   `json:"title"`
		Count int      `json:"count"`
		Stats goatDays `json:"stats"`
	} `json:"hits"`
}

type goatStats struct {
	Stats []struct {
		ID    string `json:"id"`
		Name  string `json:"name"`
		Count int    `json:"count"`
	} `json:"stats"`
}

// read asks GoatCounter's API for one statistic over whole UTC days.
func (v *Visits) read(ctx context.Context, what string, first, last time.Time, more url.Values, out any) error {
	q := url.Values{"start": {first.Format("2006-01-02") + "T00:00:00Z"}, "end": {last.Format("2006-01-02") + "T23:59:59Z"}}
	for k, vs := range more {
		q[k] = vs
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.URL.JoinPath("api/v0/stats", what).String()+"?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	req.Host = v.Site
	req.Header.Set("Authorization", "Bearer "+v.Token)
	req.Header.Set("Content-Type", "application/json")
	if err := v.do(req, out); err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	return nil
}

// View reads the numbers for the last days, today included.
func (v *Visits) View(ctx context.Context, now time.Time, days int) (*VisitsView, error) {
	last := now.UTC()
	first := last.AddDate(0, 0, 1-days)
	visitors := func(more url.Values) url.Values { // count visitors, not pages
		q := url.Values{"include_paths": {visitPath}, "path_by_name": {"true"}}
		for k, vs := range more {
			q[k] = vs
		}
		return q
	}
	top := url.Values{"limit": {strconv.Itoa(visitsTop)}}
	var total goatTotal
	var visits, before, pages goatHits
	var refs, cities, countries, browsers, screens goatStats
	g, ctx := errgroup.WithContext(ctx)
	g.Go(func() error { return v.read(ctx, "total", first, last, nil, &total) })
	g.Go(func() error {
		return v.read(ctx, "hits", first.AddDate(0, 0, -days), first.AddDate(0, 0, -1), visitors(nil), &before)
	})
	g.Go(func() error {
		return v.read(ctx, "hits", first, last, visitors(url.Values{"daily": {"true"}, "include_paths": {bothEvents}}), &visits)
	})
	g.Go(func() error {
		return v.read(ctx, "hits", first, last, url.Values{"limit": top["limit"], "exclude_paths": {bothEvents}, "path_by_name": {"true"}}, &pages)
	})
	g.Go(func() error { return v.read(ctx, "toprefs", first, last, visitors(top), &refs) })
	if v.Cities != nil {
		g.Go(func() error {
			return v.read(ctx, "toprefs", first, last, visitors(url.Values{"limit": top["limit"], "include_paths": {cityPath}}), &cities)
		})
	}
	g.Go(func() error { return v.read(ctx, "locations", first, last, visitors(top), &countries) })
	g.Go(func() error { return v.read(ctx, "browsers", first, last, visitors(top), &browsers) })
	g.Go(func() error { return v.read(ctx, "sizes", first, last, visitors(nil), &screens) })
	if err := g.Wait(); err != nil {
		return nil, err
	}

	out := &VisitsView{Site: v.Site, Days: days, Pages: total.Total - total.Events,
		Top: []VisitCount{}, Referrer: visitCounts(refs, "Typed in, or not said"), Country: visitCounts(countries, "Unknown"),
		Browser: visitCounts(browsers, "Unknown"), Screen: visitCounts(screens, "Unknown")}
	if v.Cities != nil {
		out.City = visitCounts(cities, "Unknown")
		for i, c := range out.City { // GoatCounter escapes a referrer that is no address
			if name, err := url.PathUnescape(c.Name); err == nil {
				out.City[i].Name = name
			}
		}
	}
	for _, h := range before.Hits {
		out.Before += h.Count
	}
	perDay, events := map[string]int{}, map[string]int{}
	for _, h := range visits.Hits {
		if h.Path == visitPath {
			out.Visitors = h.Count
		}
		for _, d := range h.Stats {
			events[d.Day] += d.Daily
			if h.Path == visitPath {
				perDay[d.Day] = d.Daily
			}
		}
	}
	all := map[string]int{}
	for _, d := range total.Stats {
		all[d.Day] = d.Daily
	}
	for i := range days {
		day := first.AddDate(0, 0, i).Format("2006-01-02")
		out.Daily = append(out.Daily, VisitDay{Day: day, Visitors: perDay[day], Pages: max(0, all[day]-events[day])})
	}
	for _, h := range pages.Hits {
		if h.Count > 0 {
			out.Top = append(out.Top, VisitCount{Name: h.Path, Title: h.Title, Count: h.Count})
		}
	}
	return out, nil
}

// screenNames are GoatCounter's size classes, which come without names.
var screenNames = map[string]string{"phone": "Phone", "tablet": "Tablet", "desktop": "Computer", "desktophd": "Large screen", "unknown": "Unknown"}

func visitCounts(s goatStats, unnamed string) []VisitCount {
	out := []VisitCount{}
	for _, l := range s.Stats {
		if l.Count == 0 {
			continue
		}
		name := l.Name
		if name == "" {
			name = screenNames[l.ID]
		}
		if name == "" || name == "(unknown)" {
			name = unnamed
		}
		out = append(out, VisitCount{Name: name, Count: l.Count})
	}
	return out
}

// adminOnly keeps a page's data for the console's owners. Every
// /api/admin/ path goes through it.
func (s *Server) adminOnly(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if s.public(r) {
			http.Error(w, "only the console's owner can see this: sign in at /auth/login", http.StatusForbidden)
			return
		}
		h(w, r)
	}
}

func (s *Server) visits(w http.ResponseWriter, r *http.Request) {
	days, err := strconv.Atoi(r.URL.Query().Get("days"))
	if err != nil || days < 1 || days > 365 {
		http.Error(w, "days must be from 1 to 365", http.StatusBadRequest)
		return
	}
	v, err := s.Visits.View(r.Context(), s.now(), days)
	if err != nil {
		slog.Warn("visits: read", "err", err)
		http.Error(w, "the visitor counter is not answering", http.StatusBadGateway)
		return
	}
	writeJSON(w, v)
}
