package console

import (
	"compress/gzip"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"testing"
	"time"
)

// testdata/cities.mmdb is a made-up database in DB-IP's layout, on the
// addresses kept for documentation.
func cities(t *testing.T, months ...string) (*Cities, *[]string) {
	t.Helper()
	raw, err := os.ReadFile("testdata/cities.mmdb")
	if err != nil {
		t.Fatal(err)
	}
	asked := &[]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*asked = append(*asked, r.URL.Path)
		for _, m := range months {
			if r.URL.Path == "/c-"+m+".mmdb.gz" {
				zw := gzip.NewWriter(w)
				_, _ = zw.Write(raw)
				_ = zw.Close()
				return
			}
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	return &Cities{Dir: t.TempDir(), Base: srv.URL + "/c-"}, asked
}

func TestCityNames(t *testing.T) {
	c, _ := cities(t, "2026-12")
	if got := c.Name(netip.MustParseAddr("203.0.113.0")); got != "" {
		t.Errorf("a name without a database: %q", got)
	}
	if err := c.refresh(t.Context(), time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	for in, want := range map[string]string{
		"203.0.113.0":  "Austin, Texas, United States", // without its district
		"198.51.100.0": "Berlin, Germany",              // a city that is its own region
		"192.0.2.0":    "",                             // only the country is known
		"10.0.0.0":     "",
	} {
		if got := c.Name(netip.MustParseAddr(in)); got != want {
			t.Errorf("%s: %q, want %q", in, got, want)
		}
	}
	if left, _ := os.ReadDir(c.Dir); len(left) != 0 {
		t.Errorf("%d files left behind", len(left))
	}
}

// Early in a month the new database isn't out: last month's does, and a
// loaded one stays until there is a newer.
func TestCitiesEachMonth(t *testing.T) {
	c, asked := cities(t, "2026-12", "2027-02")
	jan := time.Date(2027, 1, 1, 3, 0, 0, 0, time.UTC)
	for range 2 {
		if err := c.refresh(t.Context(), jan); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.refresh(t.Context(), jan.AddDate(0, 1, 0)); err != nil {
		t.Fatal(err)
	}
	if c.month != "2027-02" || len(*asked) != 4 {
		t.Errorf("month %s after %v", c.month, *asked)
	}
	if err := c.refresh(t.Context(), jan.AddDate(1, 0, 0)); err == nil {
		t.Error("a missing database is not an error")
	}
	if c.Name(netip.MustParseAddr("203.0.113.0")) == "" {
		t.Error("the old database is gone though no new one came")
	}
}

func TestCountCity(t *testing.T) {
	v, g := goatVisits(t)
	v.Cities, _ = cities(t, "2026-12")
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	if err := v.Cities.refresh(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer((&Server{Visits: v, Now: func() time.Time { return now }}).Handler())
	t.Cleanup(srv.Close)
	deskDo(t, http.MethodPost, srv.URL+"/count?p=/", "", map[string]string{"Origin": "https://site.example", "X-Forwarded-For": "203.0.113.77"})
	if len(g.hits) != 3 {
		t.Fatalf("GoatCounter got %d requests, want the page, the visit and the city", len(g.hits))
	}
	if got, want := g.hits[2].URL.RawQuery, "e=true&p=city&r=Austin%2C+Texas%2C+United+States&t=Cities"; got != want {
		t.Errorf("city: %s, want %s", got, want)
	}
}
