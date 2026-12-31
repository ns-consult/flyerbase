package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// A write that was acknowledged and isn't there, or that queries don't find, counts as
// lost. One that was refused doesn't.
func TestLostWritesAreFound(t *testing.T) {
	for name, c := range map[string]struct {
		forget, hide, refuse string
		lost                 int
	}{
		"all there":        {lost: 0},
		"one refused":      {refuse: "-3", lost: 0},
		"one forgotten":    {forget: "-2", lost: 2}, // it doesn't read back, and queries lack it
		"one not in query": {hide: "-4", lost: 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			docs, found := map[string]bool{}, 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				is := func(suffix string) bool { return suffix != "" && strings.HasSuffix(r.URL.Path, suffix) }
				switch {
				case strings.HasSuffix(r.URL.Path, "/aggregate"):
					_, _ = fmt.Fprintf(w, `{"result": {"n": %d}}`, found)
				case r.Method == http.MethodPost && is(c.refuse):
					http.Error(w, "no", http.StatusServiceUnavailable)
				case r.Method == http.MethodPost:
					if !is(c.forget) {
						docs[r.URL.Path] = true
						if !is(c.hide) {
							found++
						}
					}
					_, _ = fmt.Fprint(w, `{"version": 7}`)
				case !docs[r.URL.Path]:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			ctx, stop := context.WithTimeout(t.Context(), time.Second)
			defer stop()
			r := &raise{probe: &probe{}, data: srv.URL, uid: "u", run: "r", patience: 2}
			if lost := r.watch(ctx); lost != c.lost {
				t.Errorf("%d lost, want %d", lost, c.lost)
			}
		})
	}
}

func TestMeasureFindsTheLongestGap(t *testing.T) {
	ctx, stop := context.WithTimeout(t.Context(), 900*time.Millisecond)
	defer stop()
	start := time.Now()
	got := measure(ctx, 10*time.Millisecond, func() error {
		if at := time.Since(start); at > 200*time.Millisecond && at < 600*time.Millisecond {
			return fmt.Errorf("down")
		}
		return nil
	})
	if got.failed == 0 || got.gap < 380*time.Millisecond || got.gap > 700*time.Millisecond || got.first == nil {
		t.Errorf("%+v", got)
	}
}
