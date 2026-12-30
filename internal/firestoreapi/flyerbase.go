package firestoreapi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/ns-consult/flyerbase/internal/query"
)

// fbClient calls the Flyerbase Data API and realtime gateway over HTTP.
type fbClient struct {
	base string
	// rt is the realtime gateway's base URL (/v1/listen).
	rt   string
	http *http.Client
	// written is the highest version this proxy has committed; it bounds
	// read times. Reads are strong (the Data API waits for the projection
	// to reach the log head), so a write through any replica is visible
	// to the next read through any other, as Firestore promises.
	written atomic.Uint64
	// emulator maps the Firebase emulators' credentials: "Bearer owner"
	// from Admin SDKs becomes an admin. Off, a token passes through as is.
	emulator   bool
	ownerToken string // sent for "Bearer owner"; empty: an admin's
}

type fbDoc struct {
	Path    string            `json:"path"`
	Data    map[string]any    `json:"data"`
	Types   map[string]string `json:"types,omitempty"`
	Version uint64            `json:"version"`
	// The times of the events that created and last changed it. The first can be
	// unknown (docs/data-api.md).
	CreateTime *time.Time `json:"createTime,omitempty"`
	UpdateTime *time.Time `json:"updateTime,omitempty"`
	// Distance is set in a nearest query, "NaN" for none.
	Distance any `json:"distance,omitempty"`
}

// isServerSDK reports whether the caller is one of Firestore's server libraries,
// which all name themselves so (gccl is Google Cloud Client Library). The
// browser and mobile SDKs don't.
func isServerSDK(ctx context.Context) bool {
	md, _ := metadata.FromIncomingContext(ctx)
	return strings.Contains(strings.Join(md.Get("x-goog-api-client"), " "), "gccl/")
}

type fbWrite struct {
	Op   string `json:"op"`
	Path string `json:"path"`
	// Data is sent when not nil, empty too: a new document of transforms
	// only has empty fields, which the Data API needs to apply them to.
	Data       map[string]any    `json:"data,omitzero"`
	Types      map[string]string `json:"types,omitempty"`
	UpdateMask []string          `json:"updateMask,omitempty"`
	Transforms []fbTransform     `json:"transforms,omitempty"`
	IfVersion  *uint64           `json:"ifVersion,omitempty"`
	// IfUpdateTime is dataapi.BatchWrite's.
	IfUpdateTime *time.Time `json:"ifUpdateTime,omitempty"`
}

type fbRead struct {
	Path    string `json:"path"`
	Version uint64 `json:"version"`
}

// fbQueryRead is a query that a transaction read (dataapi.QueryRead).
type fbQueryRead struct {
	fbQuery
	ReadAt    uint64   `json:"readAt"`
	Positions []uint64 `json:"positions,omitempty"`
	Until     string   `json:"until,omitempty"`
}

type fbCommitResult struct {
	TransactionID string          `json:"transactionId"`
	Writes        []fbWriteResult `json:"writes"`
	// at is each written document's update time, by its path.
	at map[string]time.Time
}

type fbWriteResult struct {
	Path             string `json:"path"`
	Version          uint64 `json:"version"`
	TransformResults []any  `json:"transformResults"`
}

// fbFilter is a field filter. A composite filter is fbComposite.
type fbFilter struct {
	Field string `json:"field"`
	Op    string `json:"op"`
	Value any    `json:"value"`
	// Types names the values that are NaN or an infinity, which Value
	// spells as strings.
	Types map[string]string `json:"types,omitempty"`
}

// fbComposite ORs or ANDs filters; exactly one of its fields is set.
type fbComposite struct {
	Or  []any `json:"or,omitempty"`
	And []any `json:"and,omitempty"`
}

type fbOrder struct {
	Field     string `json:"field"`
	Direction string `json:"direction,omitempty"`
}

type fbQuery struct {
	Collection      string    `json:"collection,omitempty"`
	CollectionGroup string    `json:"collectionGroup,omitempty"`
	AllDescendants  bool      `json:"allDescendants,omitempty"`
	Parent          string    `json:"parent,omitempty"`
	Where           []any     `json:"where,omitempty"`
	OrderBy         []fbOrder `json:"orderBy,omitempty"`
	Limit           int       `json:"limit,omitempty"`
	StartAt         string    `json:"startAt,omitempty"`
	StartAfter      string    `json:"startAfter,omitempty"`
	Consistency     string    `json:"consistency,omitempty"`
	Whole           *fbWhole  `json:"whole,omitempty"`

	Nearest *query.Nearest `json:"nearest,omitempty"`
}

// fbWhole is what the client asked for, for the rules, when a query is read in
// pages.
type fbWhole struct {
	Limit  int `json:"limit,omitempty"`
	Offset int `json:"offset,omitempty"`
}

// comparePaths orders document paths as the Data API orders q's documents.
func (q fbQuery) comparePaths(a, b string) int {
	return query.Query{Collection: q.Collection, CollectionGroup: q.CollectionGroup, AllDescendants: q.AllDescendants}.ComparePaths(a, b)
}

// fbAggregation is one Data API aggregation (count, sum or avg).
type fbAggregation struct {
	Alias string `json:"alias"`
	Op    string `json:"op"`
	Field string `json:"field,omitempty"`
	UpTo  int64  `json:"upTo,omitempty"`
}

type fbAggregateRequest struct {
	fbQuery
	Aggregations []fbAggregation `json:"aggregations"`
}

type fbAggregateResult struct {
	// A number, null, or a string for NaN and the infinities.
	Result    map[string]any `json:"result"`
	ReadAt    uint64         `json:"readAt"`
	Positions []uint64       `json:"positions"`
}

type fbQueryResult struct {
	Documents  []fbDoc  `json:"documents"`
	ReadAt     uint64   `json:"readAt"`
	Positions  []uint64 `json:"positions"`
	NextCursor string   `json:"nextCursor"`
	// OmittedRules are the list rules that couldn't be asked for the query:
	// it lacks the documents that only they allow.
	OmittedRules []string `json:"omittedRules"`
}

// fbCursor is Flyerbase's query cursor, built here from Firestore cursor values.
type fbCursor struct {
	Values []json.RawMessage `json:"v"`
	Path   string            `json:"p"`
	// Doubles are the positions of values that are NaN or an infinity.
	Doubles []int `json:"d,omitempty"`
}

func (c fbCursor) encode() string {
	b, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(b)
}

// token is the caller's bearer token, forwarded to Flyerbase as it is: the
// Data API and realtime gateway verify Flyerbase and Firebase ID tokens
// (#323). With emulator set, the Firebase emulators' convention applies:
// "Bearer owner" (Admin SDKs) becomes an admin (or Config.OwnerToken), and an unsigned JWT (client
// SDKs' mockUserToken) passes through for Flyerbase's emulator to trust.
func (c *fbClient) token(ctx context.Context) string {
	md, _ := metadata.FromIncomingContext(ctx)
	var auth string
	if v := md.Get("authorization"); len(v) > 0 {
		auth = v[0]
	}
	if c.emulator && c.ownerToken != "" && auth == "Bearer owner" {
		return c.ownerToken
	}
	return mapToken(auth, c.emulator)
}

// appCheckHeader carries a Firebase App Check token, which the Data API and
// realtime gateway check when -firebase-app-check is set.
const appCheckHeader = "x-firebase-appcheck"

func appCheck(ctx context.Context) string {
	md, _ := metadata.FromIncomingContext(ctx)
	if v := md.Get(appCheckHeader); len(v) > 0 {
		return v[0]
	}
	return ""
}

func mapToken(auth string, emulator bool) string {
	tok, ok := strings.CutPrefix(auth, "Bearer ")
	if !ok || tok == "" {
		return ""
	}
	if emulator && tok == "owner" {
		return base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"firebase-admin","roles":["admin"]}`))
	}
	return tok
}

func (c *fbClient) do(ctx context.Context, method, path string, body any, out any) error {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return status.Error(codes.InvalidArgument, err.Error())
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, r)
	if err != nil {
		return status.Error(codes.Internal, err.Error())
	}
	if t := c.token(ctx); t != "" {
		req.Header.Set("Authorization", "Bearer "+t)
	}
	if a := appCheck(ctx); a != "" {
		req.Header.Set("X-Firebase-AppCheck", a)
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := c.http.Do(req)
	if err != nil {
		// The request may have reached the Data API and done its work.
		return outcomeUnknown{status.New(codes.Unavailable, err.Error())}
	}
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		return outcomeUnknown{status.New(codes.Unavailable, err.Error())}
	}
	if res.StatusCode >= 300 {
		err := fbStatus(res.StatusCode, string(b))
		if res.StatusCode == http.StatusGatewayTimeout || res.StatusCode == http.StatusBadGateway {
			return outcomeUnknown{status.Convert(err)}
		}
		return err
	}
	if out == nil {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	return dec.Decode(out)
}

// fbStatus maps a Data API status to the gRPC code Firestore returns.
func fbStatus(code int, msg string) error {
	c := codes.Unknown
	switch code {
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		c = codes.InvalidArgument
	case http.StatusUnauthorized:
		c = codes.Unauthenticated
	case http.StatusForbidden:
		c = codes.PermissionDenied
	case http.StatusNotFound:
		c = codes.NotFound
	case http.StatusConflict, http.StatusPreconditionFailed:
		c = codes.Aborted
	case http.StatusTooManyRequests:
		c = codes.ResourceExhausted
	case http.StatusServiceUnavailable:
		c = codes.Unavailable
	case http.StatusInternalServerError:
		c = codes.Internal
	case http.StatusGatewayTimeout:
		// As Firestore answers a call that ran out of time.
		c = codes.DeadlineExceeded
	}
	return status.Error(c, strings.TrimSpace(msg))
}

// get reads a document; found is false when it does not exist.
func (c *fbClient) get(ctx context.Context, path string) (d fbDoc, found bool, err error) {
	err = c.read(ctx, func() error {
		return c.do(ctx, http.MethodGet, "/v1/documents/"+path+"?consistency=strong&missing=rules", nil, &d)
	})
	if status.Code(err) == codes.NotFound {
		return fbDoc{Path: path}, false, nil
	}
	return d, err == nil, err
}

func (c *fbClient) commit(ctx context.Context, reads []fbRead, queries []json.RawMessage, writes []fbWrite) (fbCommitResult, error) {
	var res struct {
		TransactionID string `json:"transactionId"`
		Writes        []struct {
			fbWriteResult
			UpdateTime time.Time `json:"updateTime"`
		} `json:"writes"`
	}
	path := "/v1/batch"
	if writes == nil {
		writes = []fbWrite{}
	}
	body := map[string]any{"writes": writes, "idempotencyKey": newIdempotencyKey()}
	if len(reads)+len(queries) > 0 {
		path = "/v1/transactions/commit"
		body["reads"], body["queries"] = reads, queries
	}
	err := c.settle(ctx, func() error { return c.do(ctx, http.MethodPost, path, body, &res) })
	out := fbCommitResult{TransactionID: res.TransactionID, at: map[string]time.Time{}}
	if err == nil {
		for _, w := range res.Writes {
			out.Writes = append(out.Writes, w.fbWriteResult)
			out.at[w.Path] = w.UpdateTime
			for {
				cur := c.written.Load()
				if w.Version <= cur || c.written.CompareAndSwap(cur, w.Version) {
					break
				}
			}
		}
	}
	return out, err
}

// collections lists the collection ids under parent (GET /v1/collections).
func (c *fbClient) collections(ctx context.Context, parent string) ([]string, error) {
	var res struct {
		CollectionIDs []string `json:"collectionIds"`
	}
	err := c.read(ctx, func() error {
		return c.do(ctx, http.MethodGet, "/v1/collections?parent="+url.QueryEscape(parent), nil, &res)
	})
	return res.CollectionIDs, err
}

// aggregate computes aggregations in the Data API (POST /v1/aggregate).
func (c *fbClient) aggregate(ctx context.Context, q fbQuery, aggs []fbAggregation) (fbAggregateResult, error) {
	q.Consistency = "strong"
	var res fbAggregateResult
	err := c.read(ctx, func() error {
		return c.do(ctx, http.MethodPost, "/v1/aggregate", fbAggregateRequest{fbQuery: q, Aggregations: aggs}, &res)
	})
	return res, err
}

func (c *fbClient) query(ctx context.Context, q fbQuery) (fbQueryResult, error) {
	q.Consistency = "strong"
	var res fbQueryResult
	err := c.read(ctx, func() error { return c.do(ctx, http.MethodPost, "/v1/query", q, &res) })
	if q.Whole != nil && status.Code(err) == codes.InvalidArgument && strings.Contains(err.Error(), `unknown field "whole"`) {
		// A Data API from before it, while both are being updated.
		q.Whole = nil
		err = c.read(ctx, func() error { return c.do(ctx, http.MethodPost, "/v1/query", q, &res) })
	}
	return res, err
}

// sseEvent is one server-sent event from the realtime gateway.
type sseEvent struct {
	ID    string
	Event string
	Data  []byte
}

// listen opens a realtime listener (doc or query) and sends its events to
// fn until ctx ends or the stream closes.
func (c *fbClient) listen(ctx context.Context, tok, doc string, q *fbQuery, resume string, fn func(sseEvent) error) error {
	v := url.Values{}
	if doc != "" {
		v.Set("doc", doc)
		// Ask imported rules about a missing document, as Firestore does.
		v.Set("missing", "rules")
	} else {
		b, _ := json.Marshal(q)
		v.Set("query", string(b))
		if wholeQuery(*q) {
			v.Set("documents", "all")
		}
	}
	// A sync each time the log moves past the target, so the stream's read
	// time, the minimum over its targets, is not held back by an idle one.
	v.Set("sync", "progress")
	// The first snapshot holds every write committed before the target was
	// added, so a get through Listen right after a commit sees it.
	v.Set("consistency", "strong")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.rt+"/v1/listen?"+v.Encode(), nil)
	if err != nil {
		return err
	}
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	if a := appCheck(ctx); a != "" {
		req.Header.Set("X-Firebase-AppCheck", a)
	}
	if resume != "" {
		req.Header.Set("Last-Event-ID", resume)
	}
	res, err := c.http.Do(req)
	if err != nil {
		return status.Error(codes.Unavailable, err.Error())
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode >= 300 {
		b, _ := io.ReadAll(res.Body)
		return fbStatus(res.StatusCode, string(b))
	}
	if v.Has("documents") && res.Header.Get("X-Flyerbase-Documents") != "all" {
		// The gateway is older than this service, mid-upgrade, and would
		// leave documents out without a word. Ask again until it is not.
		return errReconnect
	}
	// Not a Scanner, which has a longest line: a snapshot is one line.
	rd := bufio.NewReaderSize(res.Body, 64<<10)
	var ev sseEvent
	for {
		line, err := rd.ReadString('\n')
		if err != nil {
			if err == io.EOF || ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("listen: %w", err)
		}
		line = strings.TrimSuffix(line, "\n")
		switch {
		case line == "":
			if ev.Event != "" {
				if err := fn(ev); err != nil {
					return err
				}
			}
			ev = sseEvent{}
		case strings.HasPrefix(line, "id: "):
			ev.ID = line[4:]
		case strings.HasPrefix(line, "event: "):
			ev.Event = line[7:]
		case strings.HasPrefix(line, "data: "):
			ev.Data = append(ev.Data, line[6:]...)
		}
	}
}
