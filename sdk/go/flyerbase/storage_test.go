package flyerbase_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/storage"
	"github.com/ns-consult/flyerbase/internal/testenv"
	"github.com/ns-consult/flyerbase/sdk/go/flyerbase"
)

// bareTokens takes a bearer token that is a base64url claims payload, as
// the emulator does.
type bareTokens struct{}

func (bareTokens) Verify(_ context.Context, tok string) (json.RawMessage, error) {
	return base64.RawURLEncoding.DecodeString(tok)
}

// storageAPI runs the Storage API in process over SeaweedFS
// (FLYERBASE_TEST_S3) and returns its URL.
func storageAPI(t *testing.T) string {
	t.Helper()
	endpoint, key, secret := testenv.S3(t)
	_, js := testenv.NATS(t)
	ctx := context.Background()
	blobs := storage.NewS3(storage.S3Config{Endpoint: endpoint, Bucket: fmt.Sprintf("fb-sdk-%d", time.Now().UnixNano()), AccessKey: key, SecretKey: secret})
	if err := blobs.EnsureBucket(ctx); err != nil {
		t.Fatal(err)
	}
	rs, err := rules.LoadDir("../../../internal/rules/testdata/ruleset")
	if err != nil {
		t.Fatal(err)
	}
	rsrv := httptest.NewServer(rules.Handler(rules.New(rs)))
	t.Cleanup(rsrv.Close)
	api := &storage.API{
		Blobs: blobs, Rules: &rules.Client{BaseURL: rsrv.URL}, JS: js, Project: "demo", Env: "dev",
		Auth: caller.Authenticator{Verifier: bareTokens{}}, Source: "//flyerbase/test/storage", MaxSize: 8 << 20,
	}
	if err := api.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(api.Handler())
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestStorage(t *testing.T) {
	url := storageAPI(t)
	ctx := context.Background()
	alice := flyerbase.New("http://data.invalid", token("alice"), flyerbase.WithStorageURL(url))
	obj := alice.Bucket("uploads").Object("users/alice/flyers/jazz night.png")
	png := append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte{7}, 2000)...)

	info, err := obj.Upload(ctx, bytes.NewReader(png), int64(len(png)), "image/png")
	if err != nil {
		t.Fatal(err)
	}
	if info.Size != int64(len(png)) || info.Name != "users/alice/flyers/jazz night.png" || info.EventID == "" || info.Sequence == 0 {
		t.Fatalf("upload %+v", info)
	}
	u, exp, err := obj.URL(ctx)
	if err != nil || u == "" || time.Until(exp) < 5*time.Minute {
		t.Fatalf("url %q %v %v", u, exp, err)
	}
	r, err := obj.Download(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(r)
	_ = r.Close()
	if !bytes.Equal(got, png) {
		t.Fatalf("downloaded %d bytes, want %d", len(got), len(png))
	}

	// The rules: only images, only under your own folder.
	if _, err := obj.Upload(ctx, bytes.NewReader([]byte("hi")), 2, "text/plain"); !errors.Is(err, flyerbase.ErrPermissionDenied) {
		t.Fatalf("text upload: %v", err)
	}
	bob := flyerbase.New("http://data.invalid", token("bob"), flyerbase.WithStorageURL(url))
	if _, err := bob.Bucket("uploads").Object("users/alice/flyers/jazz night.png").Download(ctx); !errors.Is(err, flyerbase.ErrPermissionDenied) {
		t.Fatalf("bob download: %v", err)
	}

	d, err := obj.Delete(ctx)
	if err != nil || d.Size != int64(len(png)) {
		t.Fatalf("delete %+v %v", d, err)
	}
	if _, _, err := obj.URL(ctx); !errors.Is(err, flyerbase.ErrNotFound) {
		t.Fatalf("after delete: %v", err)
	}
}
