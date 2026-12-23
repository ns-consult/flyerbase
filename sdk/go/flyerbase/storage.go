package flyerbase

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// WithStorageURL sets the Storage API's URL (default: the Data API's URL,
// as behind the edge gateway, which routes /v1/buckets/ to it).
func WithStorageURL(u string) Option {
	return func(c *Client) { c.storage = strings.TrimSuffix(u, "/") }
}

// BucketRef names a bucket of the Storage API (docs/storage.md).
type BucketRef struct {
	c    *Client
	Name string
}

// Bucket returns a reference to the bucket.
func (c *Client) Bucket(name string) BucketRef { return BucketRef{c: c, Name: name} }

// ObjectRef names one object, by its path in the bucket such as
// users/alice/flyer.png. The rules see the path as the object's id.
type ObjectRef struct {
	c            *Client
	Bucket, Name string
}

// Object returns a reference to the object at name.
func (b BucketRef) Object(name string) ObjectRef {
	return ObjectRef{c: b.c, Bucket: b.Name, Name: strings.Trim(name, "/")}
}

// ObjectInfo is an object as stored: what an upload or a delete returns.
type ObjectInfo struct {
	Bucket          string `json:"bucket"`
	Name            string `json:"name"`
	Size            int64  `json:"size"`
	ContentType     string `json:"contentType"`
	MD5Hash         string `json:"md5Hash"`
	EventID         string `json:"eventId"`
	Sequence        uint64 `json:"sequence"`
	RulesetRevision string `json:"rulesetRevision"`
}

func (o ObjectRef) url() string {
	base := o.c.storage
	if base == "" {
		base = o.c.url
	}
	segs := strings.Split(o.Name, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return base + "/v1/buckets/" + url.PathEscape(o.Bucket) + "/objects/" + strings.Join(segs, "/")
}

// Upload stores size bytes from r with the content type, replacing any
// object at the path. The rules decide with the object's path, size and
// content type; an upload emits an event on the log.
func (o ObjectRef) Upload(ctx context.Context, r io.Reader, size int64, contentType string) (*ObjectInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, o.url(), r)
	if err != nil {
		return nil, err
	}
	req.ContentLength = size
	req.Header.Set("Content-Type", contentType)
	var info ObjectInfo
	if err := o.c.send(req, &info); err != nil {
		return nil, err
	}
	return &info, nil
}

// URL returns a signed URL that downloads the object without a token,
// and when it expires (15 minutes).
func (o ObjectRef) URL(ctx context.Context) (string, time.Time, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, o.url()+"?alt=url", nil)
	if err != nil {
		return "", time.Time{}, err
	}
	var out struct {
		URL       string    `json:"url"`
		ExpiresAt time.Time `json:"expiresAt"`
	}
	if err := o.c.send(req, &out); err != nil {
		return "", time.Time{}, err
	}
	return out.URL, out.ExpiresAt, nil
}

// Download opens the object's content through its signed URL. Close the
// reader when done.
func (o ObjectRef) Download(ctx context.Context) (io.ReadCloser, error) {
	u, _, err := o.URL(ctx)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := o.c.http.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, &Error{Status: resp.StatusCode, Message: fmt.Sprintf("download: %s", http.StatusText(resp.StatusCode))}
	}
	return resp.Body, nil
}

// Delete deletes the object and returns what it was.
func (o ObjectRef) Delete(ctx context.Context) (*ObjectInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, o.url(), nil)
	if err != nil {
		return nil, err
	}
	var info ObjectInfo
	if err := o.c.send(req, &info); err != nil {
		return nil, err
	}
	return &info, nil
}
