package storage

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // test
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/testenv"
)

// Every kind of request that Storage makes gets through (testenv.GoogleFrontEnd).
func TestCloudStorageFrontEnd(t *testing.T) {
	endpoint, key, secret := testenv.S3(t)
	front, changed := testenv.GoogleFrontEnd(t, endpoint)
	if n := everyRequest(t, S3Config{Endpoint: front, AccessKey: key, SecretKey: secret}); changed() < n {
		t.Errorf("the front end changed only %d requests of %d", changed(), n)
	}
}

// The same with the store itself, which is Google's in the workflow cloud-storage.
func TestCloudStorage(t *testing.T) {
	endpoint, key, secret := testenv.S3(t)
	everyRequest(t, S3Config{Endpoint: endpoint, AccessKey: key, SecretKey: secret})
}

// everyRequest makes each kind of request and returns how many kinds there are.
func everyRequest(t *testing.T, c S3Config) int {
	t.Helper()
	ctx := t.Context()
	own := fmt.Sprintf("fb-google-%d", time.Now().UnixNano())
	c.Bucket = testenv.S3Bucket(t, own, func(b string) error {
		c.Bucket = b
		return NewS3(c).EnsureBucket(ctx)
	})
	s, dir := NewS3(c), own+"/up/"
	body := []byte("flyer bytes")
	sum := md5.Sum(body) //nolint:gosec // test
	steps := []struct {
		name string
		do   func(context.Context) error
	}{
		{"put", func(ctx context.Context) error {
			return s.PutGeneration(ctx, dir+"a b.gif", io.MultiReader(bytes.NewReader(body)), int64(len(body)), "image/gif", "01A")
		}},
		{"put a stream that can't be sent twice", func(ctx context.Context) error {
			big := bytes.Repeat([]byte("x"), retryableSize+1)
			return s.Put(ctx, dir+"big", io.MultiReader(bytes.NewReader(big)), int64(len(big)), "text/plain")
		}},
		{"stat", func(ctx context.Context) error {
			info, err := s.Stat(ctx, dir+"a b.gif")
			if err == nil && (info.Generation != "01A" || info.Size != int64(len(body)) || info.MD5Hash != base64.StdEncoding.EncodeToString(sum[:])) {
				err = fmt.Errorf("%+v", info)
			}
			return err
		}},
		{"mark", func(ctx context.Context) error { return s.Mark(ctx, dir+"a b.gif", "image/gif", "01B") }},
		{"copy", func(ctx context.Context) error { return s.Copy(ctx, dir+"a b.gif", dir+"c.gif", "image/gif", "01C") }},
		{"get", func(ctx context.Context) error {
			b, err := s.Get(ctx, dir+"c.gif")
			if err == nil && !bytes.Equal(b, body) {
				err = fmt.Errorf("%q", b)
			}
			return err
		}},
		{"list a page", func(ctx context.Context) error {
			keys, err := s.ListPage(ctx, dir, dir+"a b.gif", 10)
			if err == nil && !slices.Equal(keys, []string{dir + "big", dir + "c.gif"}) {
				err = fmt.Errorf("%q", keys)
			}
			return err
		}},
		{"a signed URL", func(ctx context.Context) error {
			u, err := s.SignGetWithDisposition(ctx, dir+"c.gif", time.Minute, `attachment; filename="c.gif"`)
			if err != nil {
				return err
			}
			res, err := http.Get(u) //nolint:gosec,noctx // our own URL
			if err != nil {
				return err
			}
			defer func() { _ = res.Body.Close() }()
			b, err := io.ReadAll(res.Body)
			if res.StatusCode != http.StatusOK || !bytes.Equal(b, body) || !strings.Contains(res.Header.Get("Content-Disposition"), "c.gif") {
				err = errors.Join(err, fmt.Errorf("%s %q", res.Status, b))
			}
			return err
		}},
		{"delete", func(ctx context.Context) error { return s.Delete(ctx, dir+"c.gif") }},
	}
	for _, step := range steps {
		if err := step.do(ctx); err != nil {
			t.Errorf("%s: %v", step.name, err)
		}
	}
	if _, err := s.Stat(ctx, dir+"c.gif"); !errors.Is(err, ErrNotFound) {
		t.Errorf("after the delete: %v", err)
	}
	return len(steps)
}
