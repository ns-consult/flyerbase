// Package flyerbase is the Go client for the Flyerbase Data API, for
// servers, functions, agent tools and scripts (docs/sdk-go.md). It
// imports nothing from the rest of the repository.
//
//	db := flyerbase.New("https://data.example.com", flyerbase.StaticToken(tok))
//	res, err := db.Doc("posts/p1").Create(ctx, map[string]any{"title": "Hi"})
//	snap, err := db.Doc("posts/p1").Get(ctx, flyerbase.MinVersion(res.Version))
package flyerbase

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// Data is a document's fields.
type Data = map[string]any

// TokenSource returns the bearer token for the next request; an empty
// token sends none.
type TokenSource func(ctx context.Context) (string, error)

// StaticToken always sends tok.
func StaticToken(tok string) TokenSource {
	return func(context.Context) (string, error) { return tok, nil }
}

// Client talks to one Data API.
type Client struct {
	url      string
	realtime string
	storage  string
	config   string
	token    TokenSource
	http     *http.Client
}

// Option configures a Client.
type Option func(*Client)

// WithHTTPClient sets the http.Client (default http.DefaultClient).
func WithHTTPClient(h *http.Client) Option { return func(c *Client) { c.http = h } }

// New returns a client for the Data API at baseURL. token may be nil.
func New(baseURL string, token TokenSource, opts ...Option) *Client {
	c := &Client{url: strings.TrimSuffix(baseURL, "/"), token: token, http: http.DefaultClient}
	for _, o := range opts {
		o(c)
	}
	return c
}

// Error is a refused request. Path and Version are set on a version
// conflict: the document and the version it has now.
type Error struct {
	Status  int
	Message string
	Path    string
	Version int64
}

func (e *Error) Error() string {
	return fmt.Sprintf("flyerbase: %d %s", e.Status, e.Message)
}

// Sentinel errors that errors.Is matches against an *Error by status.
var (
	ErrNotFound         = errors.New("flyerbase: not found")
	ErrConflict         = errors.New("flyerbase: conflict")
	ErrPermissionDenied = errors.New("flyerbase: permission denied")
	ErrUnauthenticated  = errors.New("flyerbase: unauthenticated")
)

// Is lets errors.Is(err, ErrNotFound) and the others match.
func (e *Error) Is(target error) bool {
	switch target {
	case ErrNotFound:
		return e.Status == http.StatusNotFound
	case ErrConflict:
		return e.Status == http.StatusConflict || e.Status == http.StatusPreconditionFailed
	case ErrPermissionDenied:
		return e.Status == http.StatusForbidden
	case ErrUnauthenticated:
		return e.Status == http.StatusUnauthorized
	}
	return false
}

// do sends a request and decodes a JSON answer into out (if not nil).
func (c *Client) do(ctx context.Context, method, path string, body any, header http.Header, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.url+path, rd)
	if err != nil {
		return err
	}
	for k, v := range header {
		req.Header[k] = v
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return c.send(req, out)
}

// send adds the token to req, sends it, and decodes a JSON answer into out
// (if not nil). A status of 300 or more is an *Error.
func (c *Client) send(req *http.Request, out any) error {
	if c.token != nil {
		tok, err := c.token(req.Context())
		if err != nil {
			return fmt.Errorf("flyerbase: token: %w", err)
		}
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		return parseAPIError(resp.StatusCode, raw)
	}
	if out == nil || len(raw) == 0 {
		return nil
	}
	return json.Unmarshal(raw, out)
}

func parseAPIError(status int, raw []byte) *Error {
	e := &Error{Status: status, Message: http.StatusText(status)}
	var body struct {
		Error   string `json:"error"`
		Path    string `json:"path"`
		Version *int64 `json:"version"`
		// The flag server's errors (OFREP) have these.
		Details string `json:"errorDetails"`
		Code    string `json:"errorCode"`
	}
	if json.Unmarshal(raw, &body) == nil {
		e.Message = cmp.Or(body.Error, body.Details, body.Code, e.Message)
		if body.Path != "" && body.Version != nil {
			e.Path, e.Version = body.Path, *body.Version
		}
	}
	return e
}

// DocumentRef names one document by its path, such as posts/p1.
type DocumentRef struct {
	c    *Client
	Path string
}

// Doc returns a reference to the document at path.
func (c *Client) Doc(path string) DocumentRef {
	return DocumentRef{c: c, Path: strings.Trim(path, "/")}
}

// ID is the document's last path segment.
func (d DocumentRef) ID() string { return d.Path[strings.LastIndex(d.Path, "/")+1:] }

func (d DocumentRef) url() string {
	segs := strings.Split(d.Path, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return "/v1/documents/" + strings.Join(segs, "/")
}

// Snapshot is a document as read. A missing document has Exists false and
// no data.
type Snapshot struct {
	Path    string `json:"path"`
	Data    Data   `json:"data"`
	Version int64  `json:"version"`
	Exists  bool   `json:"-"`
}

// DataTo decodes the document's fields into v, through JSON.
func (s *Snapshot) DataTo(v any) error {
	b, err := json.Marshal(s.Data)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// WriteResult is an accepted write.
type WriteResult struct {
	Path            string `json:"path"`
	Version         int64  `json:"version"`
	EventID         string `json:"eventId"`
	RulesetRevision string `json:"rulesetRevision"`
}

// ReadOption changes a read.
type ReadOption func(url.Values)

// MinVersion waits until the server's view has caught up with version v,
// to read your own write.
func MinVersion(v int64) ReadOption {
	return func(q url.Values) { q.Set("minVersion", strconv.FormatInt(v, 10)) }
}

// Strong makes the read see every write that was committed before it, by
// whoever and through any server, at the cost of a question to the log.
func Strong() ReadOption {
	return func(q url.Values) { q.Set("consistency", consistencyStrong) }
}

const consistencyStrong = "strong"

// Get reads the document. A missing document is not an error: the
// snapshot has Exists false.
func (d DocumentRef) Get(ctx context.Context, opts ...ReadOption) (*Snapshot, error) {
	q := url.Values{}
	for _, o := range opts {
		o(q)
	}
	p := d.url()
	if len(q) > 0 {
		p += "?" + q.Encode()
	}
	var s Snapshot
	err := d.c.do(ctx, http.MethodGet, p, nil, nil, &s)
	if errors.Is(err, ErrNotFound) {
		return &Snapshot{Path: d.Path}, nil
	}
	if err != nil {
		return nil, err
	}
	s.Exists = true
	return &s, nil
}

// WriteOption changes a write.
type WriteOption func(http.Header)

// IfVersion makes the write fail with ErrConflict unless the document is
// at version v (0: it must not exist).
func IfVersion(v int64) WriteOption {
	return func(h http.Header) { h.Set("If-Match", strconv.Quote(strconv.FormatInt(v, 10))) }
}

func header(opts []WriteOption) http.Header {
	h := http.Header{}
	for _, o := range opts {
		o(h)
	}
	return h
}

// Create creates the document; it fails with ErrConflict if it exists.
func (d DocumentRef) Create(ctx context.Context, data Data, opts ...WriteOption) (*WriteResult, error) {
	var r WriteResult
	if err := d.c.doWrite(ctx, http.MethodPost, d.url(), data, header(opts), &r); err != nil {
		return nil, err
	}
	return &r, nil
}

// Set writes the whole document, creating it if needed.
func (d DocumentRef) Set(ctx context.Context, data Data, opts ...WriteOption) (*WriteResult, error) {
	var r WriteResult
	if err := d.c.doWrite(ctx, http.MethodPut, d.url(), data, header(opts), &r); err != nil {
		return nil, err
	}
	return &r, nil
}

// Update changes the given fields (dotted paths allowed); the document
// must exist.
func (d DocumentRef) Update(ctx context.Context, fields Data, opts ...WriteOption) (*WriteResult, error) {
	var r WriteResult
	p := d.url() + "?updateMask=" + url.QueryEscape(strings.Join(maskOf(fields), ","))
	if err := d.c.doWrite(ctx, http.MethodPatch, p, fields, header(opts), &r); err != nil {
		return nil, err
	}
	return &r, nil
}

// Delete deletes the document.
func (d DocumentRef) Delete(ctx context.Context, opts ...WriteOption) (*WriteResult, error) {
	var r WriteResult
	if err := d.c.doWrite(ctx, http.MethodDelete, d.url(), nil, header(opts), &r); err != nil {
		return nil, err
	}
	return &r, nil
}
