package hosting

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/event/eventtest"
	"github.com/ns-consult/flyerbase/internal/storage"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

var origin = event.Origin{Source: "//test", AuthType: event.AuthWorkload, AuthID: "deployer"}

// memBlobs is an in-memory object store that counts writes.
type memBlobs struct {
	mu   sync.Mutex
	objs map[string][]byte
	puts int
}

func (b *memBlobs) Put(_ context.Context, key string, body io.Reader, _ int64, _ string) error {
	raw, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.objs == nil {
		b.objs = map[string][]byte{}
	}
	b.objs[key] = raw
	b.puts++
	return nil
}

func (b *memBlobs) Head(_ context.Context, key string) (int64, string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	raw, ok := b.objs[key]
	if !ok {
		return 0, "", storage.ErrNotFound
	}
	return int64(len(raw)), "", nil
}

func (b *memBlobs) Get(_ context.Context, key string) ([]byte, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	raw, ok := b.objs[key]
	if !ok {
		return nil, storage.ErrNotFound
	}
	return raw, nil
}

func setup(t *testing.T) (Env, *memBlobs) {
	t.Helper()
	_, js := testenv.NATS(t)
	blobs := &memBlobs{}
	e := Env{JS: js, Blobs: blobs, Project: "demo", Env: "dev"}
	if err := e.Ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { eventtest.CheckStream(t, js, e.Stream(), nil) })
	return e, blobs
}

func site(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func deploy(t *testing.T, e Env, dir string) (string, int) {
	t.Helper()
	m, local, err := Scan(dir)
	if err != nil {
		t.Fatal(err)
	}
	id, n, err := e.Upload(context.Background(), "www", m, local)
	if err != nil {
		t.Fatal(err)
	}
	return id, n
}

func TestUploadIsContentAddressed(t *testing.T) {
	e, blobs := setup(t)
	dir := site(t, map[string]string{
		"index.html": "<h1>hi</h1>", "copy.html": "<h1>hi</h1>", "app.js": "x()", ".env": "SECRET=1",
	})
	id1, n1 := deploy(t, e, dir)
	if n1 != 2 { // index.html and copy.html share a blob; .env is left out
		t.Fatalf("uploaded %d files, want 2", n1)
	}
	puts := blobs.puts
	id2, n2 := deploy(t, e, dir)
	if id1 != id2 || n2 != 0 {
		t.Fatalf("redeploy: id %s vs %s, uploaded %d", id1, id2, n2)
	}
	if blobs.puts != puts+1 { // only the manifest is written again
		t.Fatalf("puts %d -> %d", puts, blobs.puts)
	}
	m, err := e.Manifest(context.Background(), "www", id1)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := m.Files["/.env"]; ok || len(m.Files) != 3 {
		t.Fatalf("manifest files %v", m.Files)
	}
	if m.Files["/app.js"].ContentType != "text/javascript; charset=utf-8" {
		t.Fatalf("content type %q", m.Files["/app.js"].ContentType)
	}
}

func TestReleaseRollbackConflict(t *testing.T) {
	e, _ := setup(t)
	ctx := context.Background()
	r1, _ := deploy(t, e, site(t, map[string]string{"index.html": "one"}))
	r2, _ := deploy(t, e, site(t, map[string]string{"index.html": "two"}))

	if _, err := e.Release(ctx, "www", "live", "0000000000000000", origin); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown release: %v", err)
	}
	if _, err := e.Release(ctx, "www", "Live", r1, origin); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad channel name: %v", err)
	}
	p, err := e.Release(ctx, "www", "live", r1, origin)
	if err != nil || p.Release != r1 || p.PreviousRelease != "" || p.Event.Type != event.HostingReleased {
		t.Fatalf("release r1: %+v %v", p, err)
	}
	if p, err := e.Release(ctx, "www", "live", r1, origin); p != nil || err != nil {
		t.Fatalf("same release again: %+v %v", p, err)
	}
	p, err = e.Release(ctx, "www", "live", r2, origin)
	if err != nil || p.PreviousRelease != r1 {
		t.Fatalf("release r2: %+v %v", p, err)
	}
	p, err = e.Rollback(ctx, "www", "live", "", origin)
	if err != nil || p.Release != r1 || p.RolledBackTo != r1 || p.PreviousRelease != r2 {
		t.Fatalf("rollback: %+v %v", p, err)
	}
	cur, err := e.Current(ctx, "www", "live")
	if err != nil || cur.Release != r1 {
		t.Fatalf("current: %+v %v", cur, err)
	}
	if _, err := e.Rollback(ctx, "www", "pr-1", "", origin); !errors.Is(err, ErrNotFound) {
		t.Fatalf("rollback of an empty channel: %v", err)
	}

	// Two deployers race from the same view of the channel: one wins.
	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rel := r1
			if i%2 == 0 {
				rel = r2
			}
			_, errs[i] = e.Release(ctx, "www", "race", rel, origin)
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil && !errors.Is(err, ErrConflict) {
			t.Fatalf("race: %v", err)
		}
	}
}

func get(t *testing.T, url, host, etag string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	req.Host = host
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	b, _ := io.ReadAll(res.Body)
	return res, string(b)
}

func TestServer(t *testing.T) {
	e, _ := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r1, _ := deploy(t, e, site(t, map[string]string{
		"index.html": "home one", "about.html": "about", "docs/index.html": "docs",
		"404.html": "lost", "app.css": "body{}",
	}))
	r2, _ := deploy(t, e, site(t, map[string]string{"index.html": "home two"}))
	if _, err := e.Release(ctx, "www", "live", r1, origin); err != nil {
		t.Fatal(err)
	}

	s := &Server{Env: e, Hosts: map[string]Target{"www.example.com": {"www", "live"}}, PreviewDomain: "preview.test"}
	go func() { _ = s.Run(ctx) }()
	select {
	case <-s.Ready():
	case <-time.After(5 * time.Second):
		t.Fatal("server never caught up")
	}
	srv := httptest.NewServer(s)
	defer srv.Close()
	host := "www.example.com"

	for _, c := range []struct{ path, body string }{
		{"/", "home one"}, {"/index.html", "home one"}, {"/about", "about"},
		{"/about.html", "about"}, {"/docs", "docs"}, {"/docs/", "docs"}, {"/app.css", "body{}"},
	} {
		res, body := get(t, srv.URL+c.path, host, "")
		if res.StatusCode != http.StatusOK || body != c.body || res.Header.Get("X-Flyerbase-Release") != r1 {
			t.Fatalf("%s: %d %q", c.path, res.StatusCode, body)
		}
	}
	res, body := get(t, srv.URL+"/nope", host, "")
	if res.StatusCode != http.StatusNotFound || body != "lost" {
		t.Fatalf("404 page: %d %q", res.StatusCode, body)
	}
	res, _ = get(t, srv.URL+"/app.css", host, "")
	if res.Header.Get("Cache-Control") != "public, max-age=3600" {
		t.Fatalf("css cache-control %q", res.Header.Get("Cache-Control"))
	}
	res, _ = get(t, srv.URL+"/", host, "")
	if res.Header.Get("Cache-Control") != "no-cache" {
		t.Fatalf("html cache-control %q", res.Header.Get("Cache-Control"))
	}
	if res2, _ := get(t, srv.URL+"/", host, res.Header.Get("ETag")); res2.StatusCode != http.StatusNotModified {
		t.Fatalf("If-None-Match: %d", res2.StatusCode)
	}
	if res, _ := get(t, srv.URL+"/", "other.example.com", ""); res.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown host: %d", res.StatusCode)
	}
	if res, _ := get(t, srv.URL+"/", "www--pr-7.preview.test", ""); res.StatusCode != http.StatusNotFound {
		t.Fatalf("unreleased preview: %d", res.StatusCode)
	}

	// A preview channel serves alongside live; moving live switches content
	// without a restart.
	if _, err := e.Release(ctx, "www", "pr-7", r2, origin); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Release(ctx, "www", "live", r2, origin); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		_, b := get(t, srv.URL+"/", host, "")
		return b == "home two"
	})
	if _, b := get(t, srv.URL+"/", "www--pr-7.preview.test:443", ""); b != "home two" {
		t.Fatalf("preview body %q", b)
	}
	if res, _ := get(t, srv.URL+"/about", host, ""); res.StatusCode != http.StatusNotFound {
		t.Fatalf("about after move: %d", res.StatusCode)
	}
	if _, err := e.Rollback(ctx, "www", "live", "", origin); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		_, b := get(t, srv.URL+"/", host, "")
		return b == "home one"
	})

	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/", nil)
	req.Host = host
	if res, err := http.DefaultClient.Do(req); err != nil || res.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST: %v %v", res, err)
	} else {
		_ = res.Body.Close()
	}
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestLRUEvicts(t *testing.T) {
	c := newLRU(10)
	c.add("a", []byte("12345"))
	c.add("b", []byte("12345"))
	c.get("a")
	c.add("c", []byte("12345"))
	if _, ok := c.get("b"); ok {
		t.Fatal("b should be evicted")
	}
	if _, ok := c.get("a"); !ok {
		t.Fatal("a should stay")
	}
	c.add("big", make([]byte, 11))
	if _, ok := c.get("big"); ok {
		t.Fatal("an item over the limit is not cached")
	}
}
