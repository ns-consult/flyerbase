package boards

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// A board that is asked too much for a second gets its answer a little later.
func TestTooManyRequests(t *testing.T) {
	for name, c := range map[string]struct {
		after       string
		busy        int // how often the front turns the request away
		asked, want int
	}{
		"for a second":    {"1", 1, 2, 200},
		"for the day":     {"3600", 9, 1, 429},
		"without a time":  {"", 9, 1, 429},
		"not busy at all": {"1", 0, 1, 200},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			asked := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				asked++
				if b, _ := io.ReadAll(r.Body); string(b) != "a change" || r.Host != "shop--board.apps.example" {
					t.Errorf("request %d: %q for %s", asked, b, r.Host)
				}
				if asked <= c.busy {
					w.Header().Set("Retry-After", c.after)
					w.WriteHeader(http.StatusTooManyRequests)
				}
			}))
			defer srv.Close()
			u, _ := url.Parse(srv.URL)
			res, err := (&http.Client{Transport: toFront{u, http.DefaultTransport}}).Post("http://shop--board.apps.example/v1/commit", "text/plain", strings.NewReader("a change"))
			if err != nil {
				t.Fatal(err)
			}
			_ = res.Body.Close()
			if res.StatusCode != c.want || asked != c.asked {
				t.Errorf("%d after %d requests, want %d after %d", res.StatusCode, asked, c.want, c.asked)
			}
		})
	}
}

// Whoever has gone doesn't wait.
func TestTooManyRequestsGone(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "5")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	r, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://shop--board.apps.example/", nil)
	begin := time.Now()
	if res, err := (toFront{u, http.DefaultTransport}).RoundTrip(r); err == nil {
		_ = res.Body.Close()
		t.Error("an answer")
	}
	if time.Since(begin) > 3*time.Second {
		t.Error("it waited")
	}
}
