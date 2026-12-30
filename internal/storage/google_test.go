package storage

import (
	"bytes"
	"context"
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
func TestS3BehindGooglesFrontEnd(t *testing.T) {
	endpoint, key, secret := testenv.S3(t)
	front, changed := testenv.GoogleFrontEnd(t, endpoint)
	ctx := t.Context()
	s := NewS3(S3Config{Endpoint: front, Bucket: fmt.Sprintf("fb-google-%d", time.Now().UnixNano()), AccessKey: key, SecretKey: secret})
	if err := s.EnsureBucket(ctx); err != nil {
		t.Fatal(err)
	}
	body := []byte("flyer bytes")
	steps := []struct {
		name string
		do   func(context.Context) error
	}{
		{"put", func(ctx context.Context) error {
			return s.PutGeneration(ctx, "up/a b.gif", io.MultiReader(bytes.NewReader(body)), int64(len(body)), "image/gif", "01A")
		}},
		{"put a stream that can't be sent twice", func(ctx context.Context) error {
			big := bytes.Repeat([]byte("x"), retryableSize+1)
			return s.Put(ctx, "up/big", io.MultiReader(bytes.NewReader(big)), int64(len(big)), "text/plain")
		}},
		{"stat", func(ctx context.Context) error {
			info, err := s.Stat(ctx, "up/a b.gif")
			if err == nil && (info.Generation != "01A" || info.Size != int64(len(body)) || info.MD5Hash == "") {
				err = fmt.Errorf("%+v", info)
			}
			return err
		}},
		{"mark", func(ctx context.Context) error { return s.Mark(ctx, "up/a b.gif", "image/gif", "01B") }},
		{"copy", func(ctx context.Context) error { return s.Copy(ctx, "up/a b.gif", "up/c.gif", "image/gif", "01C") }},
		{"get", func(ctx context.Context) error {
			b, err := s.Get(ctx, "up/c.gif")
			if err == nil && !bytes.Equal(b, body) {
				err = fmt.Errorf("%q", b)
			}
			return err
		}},
		{"list a page", func(ctx context.Context) error {
			keys, err := s.ListPage(ctx, "up/", "up/a b.gif", 10)
			if err == nil && !slices.Equal(keys, []string{"up/big", "up/c.gif"}) {
				err = fmt.Errorf("%q", keys)
			}
			return err
		}},
		{"a signed URL", func(ctx context.Context) error {
			u, err := s.SignGetWithDisposition(ctx, "up/c.gif", time.Minute, `attachment; filename="c.gif"`)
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
		{"delete", func(ctx context.Context) error { return s.Delete(ctx, "up/c.gif") }},
	}
	for _, step := range steps {
		if err := step.do(ctx); err != nil {
			t.Errorf("%s: %v", step.name, err)
		}
	}
	if _, err := s.Stat(ctx, "up/c.gif"); !errors.Is(err, ErrNotFound) {
		t.Errorf("after the delete: %v", err)
	}
	if n := changed(); n < len(steps) {
		t.Errorf("the front end changed only %d requests", n)
	}
}
