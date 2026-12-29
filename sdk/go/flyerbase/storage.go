package flyerbase

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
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

// url is the address of the bucket's objects.
func (b BucketRef) url() string {
	base := b.c.storage
	if base == "" {
		base = b.c.url
	}
	return base + "/v1/buckets/" + url.PathEscape(b.Name) + "/objects"
}

func (o ObjectRef) url() string {
	segs := strings.Split(o.Name, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return o.c.Bucket(o.Bucket).url() + "/" + strings.Join(segs, "/")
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

// URLOption configures ObjectRef.URL.
type URLOption func(*urlOptions)

type urlOptions struct {
	download    string
	hasDownload bool
}

// SaveAs tells the browser to save the downloaded file under name.
func SaveAs(name string) URLOption {
	return func(o *urlOptions) {
		o.download = name
		o.hasDownload = true
	}
}

// URL returns a signed URL that downloads the object without a token,
// and when it expires (15 minutes). Pass SaveAs to give the download a
// filename.
func (o ObjectRef) URL(ctx context.Context, opts ...URLOption) (string, time.Time, error) {
	var cfg urlOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	q := url.Values{"alt": {"url"}}
	if cfg.hasDownload {
		q.Set("download", cfg.download)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, o.url()+"?"+q.Encode(), nil)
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

// ListOptions are the options of List.
type ListOptions struct {
	// PageSize is the most files and folders that a page has together, 1000
	// at most. 0 leaves it to the API.
	PageSize int
	// PageToken is the NextPageToken of the page before, from this program
	// or another one. Without it, List returns the first page.
	PageToken string
}

// ListedFile is a file as a listing has it.
type ListedFile struct {
	// Name is the full name, such as users/alice/flyer.png.
	Name        string `json:"name"`
	Size        int64  `json:"size"`
	ContentType string `json:"contentType"`
}

// Listing is what is directly in a folder, or one page of it: the files and
// folders that the caller may read, all by their full names.
type Listing struct {
	Files   []ListedFile `json:"files"`
	Folders []string     `json:"folders"`
	// NextPageToken gets the next page. Only the last page has none: one
	// with a token can be short, or empty.
	NextPageToken string `json:"nextPageToken"`
}

// maxPageSize is the largest page that the Storage API gives.
const maxPageSize = 1000

// List returns one page of the folder, with one request. The folder's name may
// have a slash at its end, and the empty one is the bucket itself. A folder
// that is empty or isn't there is an empty page and no error.
func (b BucketRef) List(ctx context.Context, folder string, opts ListOptions) (*Listing, error) {
	q := url.Values{"folder": {folder}}
	if opts.PageSize != 0 {
		q.Set("pageSize", strconv.Itoa(opts.PageSize))
	}
	if opts.PageToken != "" {
		q.Set("pageToken", opts.PageToken)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.url()+"?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	var page Listing
	if err := b.c.send(req, &page); err != nil {
		if ended := ctx.Err(); ended != nil && !errors.Is(err, ended) {
			err = fmt.Errorf("%w: %w", ended, err) // the context has a cause of its own
		}
		return nil, err
	}
	if page.Files == nil || page.Folders == nil {
		return nil, errors.New("flyerbase: the answer is no page of a folder: it has no files or no folders")
	}
	return &page, nil
}

// ListAll returns all files and folders in the folder, from as many pages as
// that takes. If one of them can't be read, it returns the error and no
// listing. The folder's name is as for List.
func (b BucketRef) ListAll(ctx context.Context, folder string) (*Listing, error) {
	all := &Listing{Files: []ListedFile{}, Folders: []string{}}
	opts := ListOptions{PageSize: maxPageSize}
	for {
		page, err := b.List(ctx, folder, opts)
		if err != nil {
			return nil, err
		}
		all.Files = append(all.Files, page.Files...)
		all.Folders = append(all.Folders, page.Folders...)
		if page.NextPageToken == "" {
			return all, nil
		}
		opts.PageToken = page.NextPageToken
	}
}
