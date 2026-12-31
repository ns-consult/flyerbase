package storage

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/caller"
)

func TestCheckFilesAgainstTheirEvents(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	put := func(name, body string) {
		t.Helper()
		if code, out := f.put(t, "alice", "users/alice/"+name, "image/png", []byte(body)); code != http.StatusOK && code != http.StatusCreated {
			t.Fatalf("put %s: %d %v", name, code, out)
		}
		time.Sleep(2 * time.Millisecond) // generations sort by the millisecond
	}
	check := func(opts CheckOptions) (CheckReport, map[string]string) {
		t.Helper()
		got := map[string]string{}
		opts.PageSize = 2
		opts.OnFile = func(c CheckedFile) {
			if c.Bucket != "uploads" || (c.Recorded == nil) != (c.Outcome == FileUnrecorded || c.Name == "users/alice/copied") || (c.Written == nil) != (c.Outcome == FileMissing) {
				t.Errorf("%+v", c)
			}
			got[c.Name] = c.Outcome
		}
		rep, err := f.api.Check(ctx, opts)
		if err != nil {
			t.Fatal(err)
		}
		return rep, got
	}
	for _, n := range []string{"same", "older", "returned", "newer", "again", "unmarked"} {
		put(n, "first "+n)
	}
	early := maps.Clone(f.blobs.objs)
	put("older", "second")
	put("missing", "x")
	for _, n := range []string{"returned", "again"} {
		req, _ := http.NewRequest(http.MethodDelete, f.srv.URL+"/v1/buckets/uploads/objects/users/alice/"+n, nil)
		req.Header.Set(caller.PayloadHeader, claims("alice"))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode >= 300 {
			t.Fatalf("delete %s: %d", n, resp.StatusCode)
		}
	}
	if rep, odd := check(CheckOptions{}); len(odd) != 0 || rep != (CheckReport{Same: 5}) {
		t.Fatalf("right after the writes: %+v %v", rep, odd)
	}

	// The store comes back as it was in between, and with uploads whose events are lost.
	f.blobs.objs = early
	put("newer", "to be lost")
	put("again", "to be lost")
	put("unrecorded", "to be lost")
	s, err := f.api.JS.Stream(ctx, "FB_DEMO_DEV_STORAGE")
	if err != nil {
		t.Fatal(err)
	}
	info, err := s.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for seq := info.State.LastSeq - 2; seq <= info.State.LastSeq; seq++ {
		if err := s.DeleteMsg(ctx, seq); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range map[string]string{"copied": "never registered", "unmarked": "first unmarked"} {
		if err := f.blobs.PutGeneration(ctx, "uploads/users/alice/"+name, strings.NewReader(body), int64(len(body)), "image/png", ""); err != nil {
			t.Fatal(err)
		}
	}
	want := map[string]string{
		"users/alice/older": FileOlder, "users/alice/missing": FileMissing, "users/alice/returned": FileReturned,
		"users/alice/newer": FileNewer, "users/alice/again": FileNewer, "users/alice/unrecorded": FileUnrecorded,
		"users/alice/copied": FileUnregistered, "users/alice/unmarked": FileUnregistered,
	}
	rep, odd := check(CheckOptions{})
	if !maps.Equal(odd, want) {
		t.Errorf("got  %v\nwant %v", odd, want)
	}
	if rep != (CheckReport{Same: 1, Missing: 1, Older: 1, Returned: 1, Newer: 2, Unrecorded: 1, Unregistered: 2}) || rep.Lost() != 3 {
		t.Errorf("counts: %+v", rep)
	}
	if rep, odd := check(CheckOptions{Bucket: "uploads", Prefix: "users/alice/un"}); len(odd) != 2 || rep.Same != 0 {
		t.Errorf("with a prefix: %+v %v", rep, odd)
	}
	if rep, odd := check(CheckOptions{Bucket: "none"}); len(odd) != 0 || rep != (CheckReport{}) {
		t.Errorf("a bucket with nothing: %+v %v", rep, odd)
	}
	if _, err := f.api.Check(ctx, CheckOptions{Bucket: "no/bucket"}); !errors.Is(err, ErrBadInput) {
		t.Errorf("a wrong bucket: %v", err)
	}
}

// A file that is uploaded while Check runs isn't reported.
func TestCheckLooksAgainAtAFileThatChanges(t *testing.T) {
	f := setup(t)
	if code, _ := f.put(t, "alice", "users/alice/a", "image/png", []byte("one")); code >= 300 {
		t.Fatal(code)
	}
	time.Sleep(2 * time.Millisecond)
	late := &lateBlobs{memBlobs: f.blobs, before: func() {
		for _, n := range []string{"a", "b"} {
			if code, _ := f.put(t, "alice", "users/alice/"+n, "image/png", []byte("two")); code >= 300 {
				t.Error(code)
			}
		}
	}}
	api := *f.api
	api.Blobs = late
	rep, err := api.Check(context.Background(), CheckOptions{OnFile: func(c CheckedFile) { t.Errorf("%+v", c) }})
	if err != nil || rep != (CheckReport{Same: 2}) {
		t.Errorf("%+v %v", rep, err)
	}
}

// lateBlobs does something between the read of the stream and the listing.
type lateBlobs struct {
	*memBlobs
	before func()
}

func (l *lateBlobs) ListPage(ctx context.Context, prefix, after string, limit int) ([]string, error) {
	if l.before != nil {
		l.before()
		l.before = nil
	}
	return l.memBlobs.ListPage(ctx, prefix, after, limit)
}
