// A small Flyerbase client for functions: the Data API with the workload's
// token and the trigger's causality headers, and dry-run deliveries.
// See docs/functions.md#dry-run.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	cloudevents "github.com/cloudevents/sdk-go/v2"
)

const (
	// dryRunExtension is set by the dispatcher (as the ce-flyerbasedryrun
	// header) on events mirrored to a candidate revision during a rollout.
	dryRunExtension = "flyerbasedryrun"
	// dryRunType is the type of the event a function answers a dry run with.
	dryRunType = "dev.flyerbase.function.v1.dryrun"
)

// isDryRun reports whether e is a mirrored delivery whose side effects must
// be recorded instead of made.
func isDryRun(e cloudevents.Event) bool {
	v, ok := e.Extensions()[dryRunExtension]
	if !ok {
		return false
	}
	s := strings.ToLower(fmt.Sprint(v))
	return s == "true" || s == "1"
}

// Doc is a document as the Data API returns it.
type Doc struct {
	Path    string         `json:"path"`
	Data    map[string]any `json:"data"`
	Version int64          `json:"version"`
	// Types names the values in Data that are not plain JSON, such as
	// {"createdAt": "timestamp"}. Give them to Set to keep them.
	Types map[string]string `json:"types"`
}

// Write is a write a dry run recorded instead of sending.
type Write struct {
	Method string `json:"method"`
	Path   string `json:"path"`
	Mask   string `json:"updateMask,omitempty"`
	Body   any    `json:"body,omitempty"`
	// Types names the values in Body that are not plain JSON.
	Types map[string]string `json:"types,omitempty"`
}

// Call is a call to another service that a dry run recorded. See Outside.
type Call struct {
	Method  string         `json:"method"`
	Address string         `json:"address"`
	Body    map[string]any `json:"body,omitempty"`
}

// HTTPError is an error response from a Flyerbase API.
type HTTPError struct {
	Status int
	Msg    string
}

func (e *HTTPError) Error() string { return fmt.Sprintf("%d: %s", e.Status, e.Msg) }

// TokenSource returns the bearer token for a call.
type TokenSource func(ctx context.Context) (string, error)

// DataAPI calls the Data API at BaseURL.
type DataAPI struct {
	BaseURL string
	Token   TokenSource
	Client  *http.Client
}

// dataFromEnv builds the client from FLYERBASE_DATA_URL and either a fixed
// FLYERBASE_TOKEN (local runs) or the projected service account token,
// exchanged at FLYERBASE_AUTH_URL. It returns nil without a Data API URL.
func dataFromEnv() *DataAPI {
	base := os.Getenv("FLYERBASE_DATA_URL")
	if base == "" {
		return nil
	}
	d := &DataAPI{BaseURL: strings.TrimRight(base, "/"), Client: http.DefaultClient}
	if t := os.Getenv("FLYERBASE_TOKEN"); t != "" {
		d.Token = func(context.Context) (string, error) { return t, nil }
		return d
	}
	file := os.Getenv("FLYERBASE_SA_TOKEN_FILE")
	if file == "" {
		file = "/var/run/secrets/flyerbase/token"
	}
	d.Token = workloadToken(d.Client, strings.TrimRight(os.Getenv("FLYERBASE_AUTH_URL"), "/"), file)
	return d
}

// workloadToken exchanges the service account token at the Auth API
// (RFC 8693) and caches the result until a minute before it expires.
func workloadToken(c *http.Client, authURL, saTokenFile string) TokenSource {
	var (
		mu      sync.Mutex
		token   string
		expires time.Time
	)
	return func(ctx context.Context) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		if token != "" && time.Now().Before(expires) {
			return token, nil
		}
		subject, err := os.ReadFile(saTokenFile)
		if err != nil {
			return "", err
		}
		form := url.Values{
			"grant_type":         {"urn:ietf:params:oauth:grant-type:token-exchange"},
			"subject_token":      {strings.TrimSpace(string(subject))},
			"subject_token_type": {"urn:ietf:params:oauth:token-type:jwt"},
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, authURL+"/v1/token", strings.NewReader(form.Encode()))
		if err != nil {
			return "", err
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, err := c.Do(req)
		if err != nil {
			return "", err
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			return "", &HTTPError{resp.StatusCode, "token exchange"}
		}
		var body struct {
			AccessToken string `json:"access_token"`
			ExpiresIn   int    `json:"expires_in"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			return "", err
		}
		if body.ExpiresIn == 0 {
			body.ExpiresIn = 300
		}
		token = body.AccessToken
		expires = time.Now().Add(time.Duration(max(0, body.ExpiresIn-60)) * time.Second)
		return token, nil
	}
}

// Data is the Data API as seen from one delivery: writes carry the event as
// their cause, and in a dry run they are recorded instead of sent.
type Data struct {
	api    *DataAPI
	cause  map[string]string
	dryRun bool

	mu     sync.Mutex
	writes []Write
	calls  []Call
}

// For returns the client for one delivery of e. A nil DataAPI gives a
// client whose calls fail, except writes in a dry run.
func (d *DataAPI) For(e cloudevents.Event) *Data {
	return &Data{api: d, cause: causeOf(e), dryRun: isDryRun(e)}
}

// causeOf is the causality headers for a write made in reaction to e: same
// correlation id, e as the cause, its hops, taint and approval. The Data API
// refuses a write whose headers don't fit the chain.
func causeOf(e cloudevents.Event) map[string]string {
	ext := e.Extensions()
	h := map[string]string{"Ce-Causationid": e.ID(), "Ce-Correlationid": e.ID(), "Ce-Hops": "0"}
	for k, header := range map[string]string{
		"correlationid": "Ce-Correlationid", "hops": "Ce-Hops", "taint": "Ce-Taint", "approvalid": "Ce-Approvalid",
	} {
		if v, ok := ext[k]; ok && fmt.Sprint(v) != "" {
			h[header] = fmt.Sprint(v)
		}
	}
	return h
}

// DryRun reports whether writes are being recorded instead of sent.
func (d *Data) DryRun() bool { return d.dryRun }

// Outside is for a call that changes something in another service, such as a
// payment. In a dry run it records the call and returns true: skip it then.
// Otherwise it does nothing and returns false. A rollout and a replay compare
// what was recorded, so put in body all that matters, such as the amount, and
// leave secrets out of both.
//
//	if !db.Outside(http.MethodPost, ledgerURL, map[string]any{"cents": cents}) {
//		// post it, with a key made of e.ID() as Idempotency-Key
//	}
func (d *Data) Outside(method, address string, body map[string]any) bool {
	if !d.dryRun {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls = append(d.calls, Call{Method: method, Address: address, Body: body})
	return true
}

// Calls returns the calls to other services recorded so far in a dry run.
func (d *Data) Calls() []Call {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]Call(nil), d.calls...)
}

// Writes returns the writes recorded so far in a dry run.
func (d *Data) Writes() []Write {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]Write(nil), d.writes...)
}

// Get reads a document; it returns nil, nil when there is none.
func (d *Data) Get(ctx context.Context, path string) (*Doc, error) {
	var doc Doc
	found, err := d.call(ctx, http.MethodGet, path, "", nil, &doc)
	if !found || err != nil {
		return nil, err
	}
	return &doc, nil
}

// Set replaces or creates the document at path. types names the values that are
// not plain JSON, as a Doc's Types do; without it a time becomes a plain text.
func (d *Data) Set(ctx context.Context, path string, fields map[string]any, types ...map[string]string) error {
	return d.write(ctx, Write{Method: http.MethodPut, Path: path, Body: fields, Types: joined(types)})
}

// Update sets the given fields of the document at path and leaves the rest.
// types is as in Set, for the given fields only.
func (d *Data) Update(ctx context.Context, path string, fields map[string]any, types ...map[string]string) error {
	mask := make([]string, 0, len(fields))
	for k := range fields {
		mask = append(mask, k)
	}
	sort.Strings(mask)
	return d.write(ctx, Write{Method: http.MethodPatch, Path: path, Mask: strings.Join(mask, ","), Body: fields, Types: joined(types)})
}

func joined(types []map[string]string) map[string]string {
	all := map[string]string{}
	for _, t := range types {
		maps.Copy(all, t)
	}
	return all
}

// Delete deletes the document at path.
func (d *Data) Delete(ctx context.Context, path string) error {
	return d.write(ctx, Write{Method: http.MethodDelete, Path: path})
}

func (d *Data) write(ctx context.Context, w Write) error {
	if d.dryRun {
		d.mu.Lock()
		d.writes = append(d.writes, w)
		d.mu.Unlock()
		return nil
	}
	var found bool
	var err error
	if len(w.Types) == 0 {
		found, err = d.call(ctx, w.Method, w.Path, w.Mask, w.Body, nil)
	} else {
		found, err = d.request(ctx, http.MethodPost, "/v1/batch", typed(w), nil)
	}
	if err == nil && !found {
		return &HTTPError{http.StatusNotFound, w.Method + " " + w.Path}
	}
	return err
}

// typed is w as a batch of one: only a batch takes the types of values.
func typed(w Write) any {
	one := map[string]any{"op": "set", "path": w.Path, "data": w.Body, "types": w.Types}
	if w.Method == http.MethodPatch {
		one["op"] = "update"
		one["updateMask"] = strings.Split(w.Mask, ",")
	}
	return map[string]any{"writes": []any{one}}
}

// call sends one request about the document at path.
func (d *Data) call(ctx context.Context, method, path, mask string, body, out any) (found bool, err error) {
	path = "/v1/documents/" + path
	if mask != "" {
		path += "?updateMask=" + url.QueryEscape(mask)
	}
	return d.request(ctx, method, path, body, out)
}

// request sends one request. found is false on a 404.
func (d *Data) request(ctx context.Context, method, path string, body, out any) (found bool, err error) {
	if d.api == nil {
		return false, errors.New("flyerbase: FLYERBASE_DATA_URL is not set")
	}
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return false, err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, d.api.BaseURL+path, r)
	if err != nil {
		return false, err
	}
	tok, err := d.api.Token(ctx)
	if err != nil {
		return false, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if method != http.MethodGet {
		for k, v := range d.cause {
			req.Header.Set(k, v)
		}
	}
	resp, err := d.api.Client.Do(req)
	if err != nil {
		return false, err
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return false, nil
	case resp.StatusCode >= 300:
		var msg bytes.Buffer
		_, _ = msg.ReadFrom(resp.Body)
		return false, &HTTPError{resp.StatusCode, method + " " + path + ": " + msg.String()}
	case out != nil:
		return true, json.NewDecoder(resp.Body).Decode(out)
	}
	return true, nil
}

// handler is the shape of handle: one delivery, its Data API client.
type handler func(ctx context.Context, e cloudevents.Event, db *Data) cloudevents.Result

// receiver adapts h to the CloudEvents SDK. In a dry run that succeeds it
// answers with a dev.flyerbase.function.v1.dryrun event listing the writes
// and calls h would have made, so they can be compared with the stable revision's.
func receiver(api *DataAPI, h handler) func(context.Context, cloudevents.Event) (*cloudevents.Event, cloudevents.Result) {
	return func(ctx context.Context, e cloudevents.Event) (*cloudevents.Event, cloudevents.Result) {
		db := api.For(e)
		res := h(withTrace(ctx, e), e, db)
		if !db.DryRun() || !cloudevents.IsACK(res) {
			return nil, res
		}
		out := cloudevents.NewEvent()
		out.SetID(e.ID())
		out.SetSource(e.Source())
		out.SetSubject(e.Subject())
		out.SetType(dryRunType)
		writes := db.Writes()
		if writes == nil {
			writes = []Write{}
		}
		answer := map[string]any{"writes": writes}
		if calls := db.Calls(); calls != nil {
			answer["calls"] = calls
		}
		if err := out.SetData(cloudevents.ApplicationJSON, answer); err != nil {
			return nil, err
		}
		return &out, nil
	}
}
