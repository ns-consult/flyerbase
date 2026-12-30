package hosting

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/storage"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// A site is deployed to a real object store and served from it, which is
// Google's in the workflow cloud-storage.
func TestCloudStorageSite(t *testing.T) {
	endpoint, key, secret := testenv.S3(t)
	e, _ := setup(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	own := fmt.Sprintf("fb-hosting-%d", time.Now().UnixNano())
	config := storage.S3Config{Endpoint: endpoint, AccessKey: key, SecretKey: secret}
	config.Bucket = testenv.S3Bucket(t, own, func(b string) error {
		config.Bucket = b
		return storage.NewS3(config).EnsureBucket(ctx)
	})
	e.Blobs, e.Prefix = storage.NewS3(config), own
	testSite(ctx, t, e)
}

// The same without a bucket.
func TestNATSSite(t *testing.T) {
	e, _ := setup(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	blobs, err := NewNATSBlobs(ctx, e.JS, "demo", "dev", 1)
	if err != nil {
		t.Fatal(err)
	}
	e.Blobs = blobs
	testSite(ctx, t, e)

	if _, _, err := blobs.Head(ctx, "nope"); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("head of nothing: %v", err)
	}
	if _, err := blobs.Get(ctx, "nope"); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("get of nothing: %v", err)
	}
	put := func(ctx context.Context) error {
		return blobs.Put(ctx, "a/b c", strings.NewReader("x"), 1, "text/plain")
	}
	if err := put(storage.OnlyNew(ctx)); err != nil {
		t.Error(err)
	}
	if err := put(storage.OnlyNew(ctx)); !errors.Is(err, storage.ErrTaken) {
		t.Errorf("a second write that may only be the first: %v", err)
	}
	if n, typ, err := blobs.Head(ctx, "a/b c"); n != 1 || typ != "text/plain" || err != nil {
		t.Errorf("head: %d %s %v", n, typ, err)
	}
}

func testSite(ctx context.Context, t *testing.T, e Env) {
	t.Helper()
	files := map[string]string{"index.html": "home", "css/a b.css": "body{}"}
	release, n := deploy(t, e, site(t, files))
	if n != 2 {
		t.Errorf("uploaded %d files, want 2", n)
	}
	if again, n := deploy(t, e, site(t, files)); again != release || n != 0 {
		t.Errorf("a second deploy uploaded %d files to %s, want none to %s", n, again, release)
	}
	if _, err := e.Release(ctx, "www", "live", release, origin); err != nil {
		t.Fatal(err)
	}
	s := &Server{Env: e, Hosts: map[string]Target{"www.example.com": {"www", "live"}}}
	go func() { _ = s.Run(ctx) }()
	select {
	case <-s.Ready():
	case <-time.After(10 * time.Second):
		t.Fatal("server never caught up")
	}
	srv := httptest.NewServer(s)
	defer srv.Close()
	for path, want := range map[string]string{"/": "home", "/css/a%20b.css": "body{}"} {
		if res, body := get(t, srv.URL+path, "www.example.com", ""); res.StatusCode != http.StatusOK || body != want {
			t.Errorf("%s: %d %q", path, res.StatusCode, body)
		}
	}
}
