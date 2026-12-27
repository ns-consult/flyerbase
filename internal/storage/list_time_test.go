package storage

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/caller"
)

// TestListTime: a listing ends its page when its time is over, however many
// files there are that the caller may not read, and the pages together still
// have all that they may.
func TestListTime(t *testing.T) {
	w := newListFilesWorld(t)
	w.api.Rules = listFilesMay(func(path string) bool { return !strings.Contains(path, "hidden") })
	w.api.ListTime = time.Nanosecond // each page ends after its first look
	in := "in"
	var want []string
	for i := range 4 {
		f := fmt.Sprintf("%s/%d", in, i)
		w.put(f+"-seen.png", f+"/a-seen.png", f+"/hidden-z.png")
		want = append(want, f+"-seen.png", f+"/")
		for j := range 40 {
			w.put(fmt.Sprintf("%s-hidden-%02d.png", f, j), fmt.Sprintf("%s/Hidden-hidden-%02d.png", f, j))
		}
	}
	for j := range 40 {
		w.put(fmt.Sprintf("%s/only/hidden-%02d.png", in, j))
	}
	slices.Sort(want)

	var stats atomic.Int64
	w.store.calls = func(call, _ string) error {
		if call == "stat" {
			stats.Add(1)
		}
		return nil
	}
	for _, size := range []int{1, 3, 100} {
		var got []string
		empty := 0
		q := url.Values{"folder": {in}, "pageSize": {fmt.Sprint(size)}}
		for page := 0; ; page++ {
			stats.Store(0)
			p := w.get(listFilesUser("ana"), q)
			if p.status != http.StatusOK || page > 500 {
				t.Fatalf("%d each, page %d: %d %s", size, page, p.status, p.whole)
			}
			if n := stats.Load(); n > listChecks {
				t.Fatalf("%d each, page %d looked at %d files after its time", size, page, n)
			}
			names := p.names()
			if got = append(got, names...); len(names) == 0 {
				empty++
			}
			if p.token == "" {
				break
			}
			for _, as := range listFilesDecoded(p.token) {
				if strings.Contains(as, "hidden") {
					t.Fatalf("the token %q names a file that is kept from the caller", p.token)
				}
			}
			q.Set("pageToken", p.token)
		}
		if slices.Sort(got); !slices.Equal(got, want) {
			t.Errorf("%d each: %q, want %q", size, got, want)
		}
		if empty == 0 {
			t.Errorf("%d each: no page ended early", size)
		}
	}
}

// TestListTimeBounded: somebody who may read nothing gets an answer in time
// from a slow store with files without end.
func TestListTimeBounded(t *testing.T) {
	w := newListFilesWorld(t)
	w.api.Rules = listFilesMay(func(string) bool { return false })
	for i := range 20_000 {
		w.put(fmt.Sprintf("%05d.png", i))
	}
	w.store.calls = func(string, string) error { time.Sleep(5 * time.Millisecond); return nil } // 6 s for all
	w.api.ListTime = 50 * time.Millisecond
	start := time.Now()
	l, err := w.api.List(context.Background(), caller.Principal{}, w.bucket, "", ListOptions{})
	if took := time.Since(start); err != nil || took > 3*time.Second || len(l.Files)+len(l.Folders) != 0 || l.NextPageToken == "" {
		t.Fatalf("after %s: %+v, %v", took, l, err)
	}
	if again, err := w.api.List(context.Background(), caller.Principal{}, w.bucket, "", ListOptions{}); err != nil || len(again.NextPageToken) != len(l.NextPageToken) {
		t.Errorf("the length of a token shouldn't tell how far it got: %v", err)
	}
}

// TestSealedPageToken: such a token is good for its folder alone, in each
// instance with the same key and in no other.
func TestSealedPageToken(t *testing.T) {
	a, same, other := &API{PageKey: []byte("one")}, &API{PageKey: []byte("one")}, &API{PageKey: []byte("two")}
	token, err := a.sealPageToken("b", "f/", "a.png", "hidden.png")
	if err != nil {
		t.Fatal(err)
	}
	if last, after, err := same.parsePageToken("b", "f/", token); err != nil || last != "a.png" || after != "hidden.png" {
		t.Errorf("got %q, %q, %v", last, after, err)
	}
	for name, parse := range map[string]func() error{
		"another folder": func() error { _, _, err := a.parsePageToken("b", "g/", token); return err },
		"another bucket": func() error { _, _, err := a.parsePageToken("c", "f/", token); return err },
		"another key":    func() error { _, _, err := other.parsePageToken("b", "f/", token); return err },
		"a changed one":  func() error { _, _, err := a.parsePageToken("b", "f/", token[:len(token)-4]+"AAAA"); return err },
		"a short one":    func() error { _, _, err := a.parsePageToken("b", "f/", "~AAAA"); return err },
		"no base64":      func() error { _, _, err := a.parsePageToken("b", "f/", "~~"); return err },
	} {
		if err := parse(); !errors.Is(err, ErrBadInput) {
			t.Errorf("%s: got %v, want an ErrBadInput", name, err)
		}
	}
}
