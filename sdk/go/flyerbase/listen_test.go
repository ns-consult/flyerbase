package flyerbase_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/sdk/go/flyerbase"
)

func next(t *testing.T, l *flyerbase.Listener) *flyerbase.View {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	v, err := l.Next(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// nextChange skips views without changes (a snapshot that is behind the
// write, which then follows as a change).
func nextChange(t *testing.T, l *flyerbase.Listener, want flyerbase.ChangeType, path string) *flyerbase.View {
	t.Helper()
	for {
		v := next(t, l)
		for _, c := range v.Changes {
			if c.Doc.Path == path && c.Type == want {
				return v
			}
		}
		if len(v.Changes) > 0 {
			t.Fatalf("want %s %s, got %+v", want, path, v.Changes)
		}
	}
}

func TestQueryListener(t *testing.T) {
	url := emulator(t)
	ctx := context.Background()
	db := flyerbase.New(url, token("ln"))
	posts := db.Collection("posts")
	l := posts.Where(flyerbase.Where("owner", "==", "ln")).OrderBy("title", false).Limit(10).Listen(ctx)
	defer l.Close()
	if v := next(t, l); len(v.Docs) != 0 || len(v.Changes) != 0 {
		t.Fatalf("first view %+v", v)
	}

	b := post("ln")
	b["title"] = "b"
	if _, err := posts.Doc("l2").Create(ctx, b); err != nil {
		t.Fatal(err)
	}
	v := nextChange(t, l, flyerbase.Added, "posts/l2")
	if len(v.Docs) != 1 || v.Docs[0].Data["title"] != "b" || v.ReadAt == 0 {
		t.Fatalf("after create %+v", v)
	}
	a := post("ln")
	a["title"] = "a"
	if _, err := posts.Doc("l1").Create(ctx, a); err != nil {
		t.Fatal(err)
	}
	v = nextChange(t, l, flyerbase.Added, "posts/l1")
	if len(v.Docs) != 2 || v.Docs[0].Path != "posts/l1" || v.Changes[0].NewIndex != 0 {
		t.Fatalf("order %+v", v.Docs)
	}
	// Moving l1 after l2 reorders the view.
	if _, err := posts.Doc("l1").Update(ctx, flyerbase.Data{"title": "c"}); err != nil {
		t.Fatal(err)
	}
	v = nextChange(t, l, flyerbase.Modified, "posts/l1")
	if v.Docs[0].Path != "posts/l2" || v.Docs[1].Data["title"] != "c" {
		t.Fatalf("after move %+v %+v", v.Docs[0], v.Docs[1])
	}
	if _, err := posts.Doc("l2").Delete(ctx); err != nil {
		t.Fatal(err)
	}
	v = nextChange(t, l, flyerbase.Removed, "posts/l2")
	if len(v.Docs) != 1 || v.Changes[0].NewIndex != -1 {
		t.Fatalf("after delete %+v", v)
	}

	l.Close()
	if _, err := l.Next(ctx); !errors.Is(err, flyerbase.ErrListenerClosed) {
		t.Fatal(err)
	}
}

func TestDocListener(t *testing.T) {
	url := emulator(t)
	ctx := context.Background()
	db := flyerbase.New(url, token("dl"))
	ref := db.Doc("posts/dl1")
	l := ref.Listen(ctx)
	defer l.Close()
	if v := next(t, l); len(v.Docs) != 0 {
		t.Fatalf("first view %+v", v)
	}
	if _, err := ref.Create(ctx, post("dl")); err != nil {
		t.Fatal(err)
	}
	v := nextChange(t, l, flyerbase.Added, "posts/dl1")
	if len(v.Docs) != 1 || !v.Docs[0].Exists || v.Docs[0].Data["owner"] != "dl" {
		t.Fatalf("%+v", v.Docs)
	}

	// A query the rules refuse ends the listener with the server's error.
	bad := db.Collection("posts").Limit(100).Listen(ctx) // the rules cap pages at 50
	defer bad.Close()
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if _, err := bad.Next(cctx); !errors.Is(err, flyerbase.ErrPermissionDenied) {
		t.Fatalf("refused listener: %v", err)
	}
}

// cutOnce ends the first listen response after its first event, as a
// dropped connection would, and records each request's Last-Event-ID.
type cutOnce struct {
	mu   sync.Mutex
	n    int
	last []string
}

func (c *cutOnce) RoundTrip(r *http.Request) (*http.Response, error) {
	res, err := http.DefaultTransport.RoundTrip(r)
	if err != nil || !strings.HasPrefix(r.URL.Path, "/v1/listen") {
		return res, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.last = append(c.last, r.Header.Get("Last-Event-ID"))
	c.n++
	if c.n == 1 {
		res.Body = &firstEvent{rc: res.Body}
	}
	return res, nil
}

type firstEvent struct {
	rc   io.ReadCloser
	seen []byte
}

func (f *firstEvent) Read(p []byte) (int, error) {
	if bytes.Contains(f.seen, []byte("\n\n")) {
		return 0, io.ErrUnexpectedEOF
	}
	n, err := f.rc.Read(p[:1])
	f.seen = append(f.seen, p[:n]...)
	return n, err
}

func (f *firstEvent) Close() error { return f.rc.Close() }

func TestListenerResumes(t *testing.T) {
	url := emulator(t)
	ctx := context.Background()
	tr := &cutOnce{}
	db := flyerbase.New(url, token("rs"), flyerbase.WithHTTPClient(&http.Client{Transport: tr}))
	ref := db.Doc("posts/rs1")
	l := ref.Listen(ctx)
	defer l.Close()
	first := next(t, l)
	if len(first.Docs) != 0 {
		t.Fatalf("%+v", first)
	}
	if _, err := ref.Create(ctx, post("rs")); err != nil {
		t.Fatal(err)
	}
	nextChange(t, l, flyerbase.Added, "posts/rs1")
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if len(tr.last) < 2 || tr.last[0] != "" || tr.last[1] == "" {
		t.Fatalf("Last-Event-ID per request: %q", tr.last)
	}
}
