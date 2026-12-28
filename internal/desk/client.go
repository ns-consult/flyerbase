package desk

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/query"
)

// Client calls one env's Data API with one caller's credentials: the
// desk's own, or those of the person or agent it is answering.
type Client struct {
	// URL is the Data API's base URL, such as http://flyerbase-data:8080.
	URL string
	// HTTP makes the calls; nil means http.DefaultClient.
	HTTP *http.Client
	// Auth sets the request's credentials. Nil sends none, which the
	// rules see as a signed-out visitor.
	Auth func(*http.Request) error
	// Kept, if set, is what the client has read before of documents that never change
	// (Desk.byProblem).
	Kept *Kept
}

// Error is a Data API refusal. A version conflict names the document
// that moved and its version in the log, when the server knows them.
type Error struct {
	Status  int
	Msg     string
	Path    string
	Version uint64
}

func (e *Error) Error() string { return fmt.Sprintf("data api: %d: %s", e.Status, e.Msg) }

// conflict is the document a 409 names and its version in the log, or ""
// and 0.
func conflict(err error) (string, uint64) {
	var e *Error
	if errors.As(err, &e) && e.Status == http.StatusConflict {
		return e.Path, e.Version
	}
	return "", 0
}

// status is the HTTP status of a Data API refusal, or 0.
func status(err error) int {
	var e *Error
	if errors.As(err, &e) {
		return e.Status
	}
	return 0
}

// Get reads one document.
func (c Client) Get(ctx context.Context, path string) (dataapi.Doc, error) {
	return c.GetAt(ctx, path, 0)
}

// GetAt reads a document once the projection has applied minVersion, such
// as the version a conflict names, so the read isn't older than the log.
func (c Client) GetAt(ctx context.Context, path string, minVersion uint64) (dataapi.Doc, error) {
	u := "/v1/documents/" + escapePath(path)
	if minVersion > 0 {
		u += "?minVersion=" + strconv.FormatUint(minVersion, 10)
	}
	var d dataapi.Doc
	err := c.do(ctx, http.MethodGet, u, nil, &d)
	return d, err
}

// maxPages bounds how many pages Query reads, so a runaway collection
// can't hold the desk.
const maxPages = 20

// longPages are the collections whose documents can be over 100 KB each: tests, wrong fixes and
// what a check said. The Data API holds a page of them in memory several times over, so Query
// reads these in smaller ones, and more of them.
var longPages = []string{"specs", "attacks", "cards", "verdicts", "handins"}

// longPage is how many of those are read at a time.
const longPage = 20

// Query runs a structured query and reads every page, up to maxPages of the Data API's size.
func (c Client) Query(ctx context.Context, q query.Query) ([]dataapi.Doc, error) {
	return c.query(ctx, q, dataapi.ConsistencyEventual)
}

// QueryLatest is Query once the projection has applied every write
// committed so far, in every shard. What is read after it is as new.
func (c Client) QueryLatest(ctx context.Context, q query.Query) ([]dataapi.Doc, error) {
	return c.query(ctx, q, dataapi.ConsistencyStrong)
}

func (c Client) query(ctx context.Context, q query.Query, consistency string) ([]dataapi.Doc, error) {
	pages := maxPages
	if q.Limit == 0 && slices.Contains(longPages, q.Collection) {
		q.Limit, pages = longPage, maxPages*query.DefaultLimit/longPage
	}
	var docs []dataapi.Doc
	for range pages {
		var res dataapi.QueryResult
		if err := c.do(ctx, http.MethodPost, "/v1/query", dataapi.QueryRequest{Query: q, Consistency: consistency}, &res); err != nil {
			return nil, err
		}
		docs = append(docs, res.Documents...)
		if res.NextCursor == "" {
			return docs, nil
		}
		q.StartAfter = res.NextCursor
	}
	return nil, fmt.Errorf("query %s: more than %d pages", q.Collection, pages)
}

// Page runs a structured query and reads its first page alone: at most
// q.Limit documents, or the Data API's page size. Query reads on, and
// with a small limit would read every match a few at a time.
func (c Client) Page(ctx context.Context, q query.Query) ([]dataapi.Doc, error) {
	return c.page(ctx, q, dataapi.ConsistencyEventual)
}

// PageLatest is Page once the projection has applied every write committed so
// far, as QueryLatest is Query.
func (c Client) PageLatest(ctx context.Context, q query.Query) ([]dataapi.Doc, error) {
	return c.page(ctx, q, dataapi.ConsistencyStrong)
}

func (c Client) page(ctx context.Context, q query.Query, consistency string) ([]dataapi.Doc, error) {
	var res dataapi.QueryResult
	if err := c.do(ctx, http.MethodPost, "/v1/query", dataapi.QueryRequest{Query: q, Consistency: consistency}, &res); err != nil {
		return nil, err
	}
	return res.Documents, nil
}

// Check asks the log whether documents are still at the versions they
// were read at. A 409 names the first that moved and its version now.
func (c Client) Check(ctx context.Context, reads ...dataapi.ReadVersion) error {
	var res dataapi.CommitResult
	return c.do(ctx, http.MethodPost, "/v1/transactions/commit", dataapi.CommitRequest{Reads: reads}, &res)
}

// Commit writes all of a batch or none of it.
func (c Client) Commit(ctx context.Context, writes ...dataapi.BatchWrite) (dataapi.CommitResult, error) {
	var res dataapi.CommitResult
	err := c.do(ctx, http.MethodPost, "/v1/batch", dataapi.CommitRequest{Writes: writes}, &res)
	return res, err
}

// Transact is Commit if some documents are still at the versions they were read at, or
// still aren't there if that is 0. Otherwise it writes nothing, and a 409 names the first
// that moved.
func (c Client) Transact(ctx context.Context, reads []dataapi.ReadVersion, writes ...dataapi.BatchWrite) (dataapi.CommitResult, error) {
	var res dataapi.CommitResult
	err := c.do(ctx, http.MethodPost, "/v1/transactions/commit", dataapi.CommitRequest{Reads: reads, Writes: writes}, &res)
	return res, err
}

func (c Client) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(c.URL, "/")+path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.Auth != nil {
		if err := c.Auth(req); err != nil {
			return err
		}
	}
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return noAnswer(ctx, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return noAnswer(ctx, err)
	}
	if resp.StatusCode >= 300 {
		var e struct {
			Error   string `json:"error"`
			Path    string `json:"path"`
			Version uint64 `json:"version"`
		}
		msg := strings.TrimSpace(string(b))
		if json.Unmarshal(b, &e) == nil && e.Error != "" {
			msg = e.Error
		}
		return &Error{Status: resp.StatusCode, Msg: msg, Path: e.Path, Version: e.Version}
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(b, out)
}

// noAnswer is the error of a call that the Data API didn't answer, unless the caller gave up.
func noAnswer(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return err
	}
	return fmt.Errorf("%w: %w", errAway, err)
}

func escapePath(p string) string {
	segs := strings.Split(p, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return strings.Join(segs, "/")
}

func ptr[T any](v T) *T { return &v }
