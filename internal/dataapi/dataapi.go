// Package dataapi is the Flyerbase Data API for single documents.
//
// Writes are appends to the commit log with optimistic concurrency, after the
// rules engine allows them. Reads come from the projection, optionally
// waiting until it has caught up with a version the caller already holds.
// See docs/data-api.md.
package dataapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/telemetry"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = telemetry.Tracer("dataapi")

func endSpan(span trace.Span, err error) {
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	span.End()
}

// Authorizer decides requests. *rules.Engine satisfies it in process, and
// rules.Client over HTTP.
type Authorizer interface {
	Evaluate(ctx context.Context, r rules.Request) (rules.Decision, error)
}

// API serves documents for one database.
type API struct {
	Log   *commitlog.Log
	Store *projection.Store
	Rules Authorizer
	// Types maps a top-level collection to its Cedar entity type, such as
	// "posts" -> "Post". Collections without a type can only be reached by
	// rules that do not mention the resource's attributes, which in practice
	// means they are closed.
	Types map[string]string
	// Source is the CloudEvents source of events this API writes.
	Source string
	// ReadWait bounds how long a read waits for minVersion. Default 2 s.
	ReadWait time.Duration
	// Verifier checks Authorization: Bearer tokens. The gateway verifies
	// them first; the API verifies again so nothing trusts a header a caller
	// could set. Requests without a token are unauthenticated.
	Verifier TokenVerifier
	// TrustPayloadHeader reads claims from X-Jwt-Payload without a
	// signature check. Only for tests and local development, and ignored
	// when Verifier is set.
	TrustPayloadHeader bool
}

// TokenVerifier verifies a bearer token and returns its JSON payload.
type TokenVerifier interface {
	Verify(ctx context.Context, token string) (json.RawMessage, error)
}

// Principal is the caller, as the gateway verified it.
type Principal struct {
	AuthType   event.AuthType
	ID         string
	Roles      []string
	OnBehalfOf string
	AgentRev   string
}

func (p Principal) ref() rules.Ref {
	switch p.AuthType {
	case event.AuthUser, event.AuthAnonymous:
		roles := make([]any, len(p.Roles))
		for i, r := range p.Roles {
			roles[i] = r
		}
		return rules.Ref{Type: "User", ID: p.ID, Properties: map[string]any{
			"roles": roles, "emailVerified": p.AuthType == event.AuthUser,
		}}
	case event.AuthAgent:
		return rules.Ref{Type: "Agent", ID: p.ID}
	case event.AuthWorkload:
		return rules.Ref{Type: "Workload", ID: p.ID}
	}
	return rules.Ref{Type: "Guest", ID: "anonymous", Properties: map[string]any{}}
}

// Errors the HTTP layer maps to status codes.
var (
	ErrNotFound        = errors.New("not found")
	ErrDenied          = errors.New("permission denied")
	ErrConflict        = commitlog.ErrConflict
	ErrBadInput        = errors.New("bad request")
	ErrNotLatest       = projection.ErrNotCaughtUp
	ErrUnauthenticated = errors.New("unauthenticated")
)

// Doc is a document as the API returns it.
type Doc struct {
	Path    string         `json:"path"`
	Data    map[string]any `json:"data"`
	Version uint64         `json:"version"`
}

// WriteResult is returned by every write.
type WriteResult struct {
	Path     string `json:"path"`
	Version  uint64 `json:"version"`
	EventID  string `json:"eventId"`
	Revision string `json:"rulesetRevision"`
}

// Get reads a document. If minVersion > 0 the read waits until the
// projection has applied at least that version (read-your-writes).
func (a *API) Get(ctx context.Context, p Principal, docPath string, minVersion uint64) (_ Doc, err error) {
	ctx, span := tracer.Start(ctx, "dataapi.get", trace.WithAttributes(attribute.String("flyerbase.path", docPath)))
	defer func() { endSpan(span, err) }()
	if err := checkDocPath(docPath); err != nil {
		return Doc{}, err
	}
	if minVersion > 0 {
		wait := a.ReadWait
		if wait == 0 {
			wait = 2 * time.Second
		}
		if err := a.Store.WaitFor(ctx, minVersion, wait); err != nil {
			return Doc{}, err
		}
	}
	d, found, err := a.Store.Get(ctx, docPath)
	if err != nil {
		return Doc{}, err
	}
	if !found {
		return Doc{}, ErrNotFound
	}
	if err := a.authorize(ctx, p, "get", docPath, d.Data, nil); err != nil {
		return Doc{}, err
	}
	return Doc{Path: docPath, Data: d.Data, Version: d.Seq}, nil
}

// Create writes a new document; it fails if one exists.
func (a *API) Create(ctx context.Context, p Principal, docPath string, data map[string]any, tp string) (WriteResult, error) {
	return a.write(ctx, p, docPath, writeOp{kind: event.DocumentCreated, data: data, expect: 0, traceparent: tp})
}

// Set replaces a document, creating it if needed. ifVersion, when not
// commitlog.Any, must match the current version (0: must not exist).
func (a *API) Set(ctx context.Context, p Principal, docPath string, data map[string]any, ifVersion uint64, tp string) (WriteResult, error) {
	return a.write(ctx, p, docPath, writeOp{kind: "set", data: data, expect: ifVersion, traceparent: tp})
}

// Update changes the fields in mask, taking values from data. A field in the
// mask but absent from data is removed.
func (a *API) Update(ctx context.Context, p Principal, docPath string, data map[string]any, mask []string, ifVersion uint64, tp string) (WriteResult, error) {
	if len(mask) == 0 {
		mask = slices.Sorted(maps.Keys(data))
	}
	return a.write(ctx, p, docPath, writeOp{kind: event.DocumentUpdated, data: data, mask: mask, expect: ifVersion, traceparent: tp})
}

// Delete removes a document.
func (a *API) Delete(ctx context.Context, p Principal, docPath string, ifVersion uint64, tp string) (WriteResult, error) {
	return a.write(ctx, p, docPath, writeOp{kind: event.DocumentDeleted, expect: ifVersion, traceparent: tp})
}

type writeOp struct {
	kind        string
	data        map[string]any
	mask        []string
	expect      uint64
	traceparent string
}

func (a *API) write(ctx context.Context, p Principal, docPath string, op writeOp) (_ WriteResult, err error) {
	ctx, span := tracer.Start(ctx, "dataapi.write", trace.WithAttributes(
		attribute.String("flyerbase.path", docPath), attribute.String("flyerbase.op", op.kind)))
	defer func() { endSpan(span, err) }()
	if tp := telemetry.TraceParent(ctx); tp != "" {
		// Consumers of the event continue this trace.
		op.traceparent = tp
	}
	if err := checkDocPath(docPath); err != nil {
		return WriteResult{}, err
	}
	cur, version, exists, err := a.Log.Current(ctx, docPath)
	if err != nil {
		return WriteResult{}, err
	}
	if op.expect != commitlog.Any && op.expect != version {
		return WriteResult{}, fmt.Errorf("%w: %s is at version %d, not %d", ErrConflict, docPath, version, op.expect)
	}
	var old map[string]any
	if exists {
		var dd event.DocumentData
		_ = json.Unmarshal(cur.Data, &dd)
		old = dd.New
	}

	typ, action, next, mask := op.kind, "", map[string]any(nil), op.mask
	switch op.kind {
	case event.DocumentCreated:
		if exists {
			return WriteResult{}, fmt.Errorf("%w: %s already exists", ErrConflict, docPath)
		}
		action, next = "create", op.data
	case "set":
		if exists {
			typ, action, next = event.DocumentUpdated, "update", op.data
			mask = changedFields(old, op.data)
		} else {
			typ, action, next = event.DocumentCreated, "create", op.data
		}
	case event.DocumentUpdated:
		if !exists {
			return WriteResult{}, ErrNotFound
		}
		action = "update"
		next = maps.Clone(old)
		for _, f := range mask {
			if v, ok := op.data[f]; ok {
				next[f] = v
			} else {
				delete(next, f)
			}
		}
	case event.DocumentDeleted:
		if !exists {
			return WriteResult{}, ErrNotFound
		}
		action = "delete"
	}

	// Create authorizes the proposed document; update and delete authorize
	// the current one, with the update mask in context.
	subjectDoc := old
	if action == "create" {
		subjectDoc = next
	}
	var rctx map[string]any
	if action == "update" {
		m := make([]any, len(mask))
		for i, f := range mask {
			m[i] = f
		}
		rctx = map[string]any{"updateMask": m}
	}
	dec, err := a.decide(ctx, p, action, docPath, subjectDoc, rctx)
	if err != nil {
		return WriteResult{}, err
	}

	ev, err := event.New(typ, "documents/"+docPath, event.Origin{
		Source: a.Source, AuthType: p.AuthType, AuthID: p.ID, TraceParent: op.traceparent,
		OnBehalfOf: p.OnBehalfOf, AgentRevision: p.AgentRev, Sensitivity: event.Internal,
	}, event.DocumentData{Old: old, New: next, UpdateMask: mask})
	if err != nil {
		return WriteResult{}, fmt.Errorf("%w: %w", ErrBadInput, err)
	}
	ev.RulesetRevision = dec.Revision
	ev.PartitionKey = docPath
	seq, err := a.Log.Append(ctx, docPath, version, ev)
	if err != nil {
		return WriteResult{}, err
	}
	span.SetAttributes(attribute.Int64("flyerbase.version", int64(seq)), attribute.String("flyerbase.event_id", ev.ID))
	return WriteResult{Path: docPath, Version: seq, EventID: ev.ID, Revision: dec.Revision}, nil
}

func (a *API) authorize(ctx context.Context, p Principal, action, docPath string, doc map[string]any, rctx map[string]any) error {
	_, err := a.decide(ctx, p, action, docPath, doc, rctx)
	return err
}

func (a *API) decide(ctx context.Context, p Principal, action, docPath string, doc map[string]any, rctx map[string]any) (rules.Decision, error) {
	coll := strings.SplitN(docPath, "/", 2)[0]
	typ, ok := a.Types[coll]
	if !ok {
		return rules.Decision{}, fmt.Errorf("%w: no rules cover collection %q", ErrDenied, coll)
	}
	if doc == nil {
		doc = map[string]any{}
	}
	d, err := a.Rules.Evaluate(ctx, rules.Request{
		Subject:  p.ref(),
		Action:   action,
		Resource: rules.Ref{Type: typ, ID: path.Base(docPath), Properties: doc, Parents: []rules.Ref{{Type: "Collection", ID: coll}}},
		Context:  rctx,
	})
	if err != nil {
		if rules.IsBadInput(err) {
			return d, fmt.Errorf("%w: document does not match the %s schema: %w", ErrBadInput, typ, err)
		}
		return d, err
	}
	if !d.Allow {
		return d, ErrDenied
	}
	return d, nil
}

func changedFields(old, next map[string]any) []string {
	var out []string
	for k, v := range next {
		ov, ok := old[k]
		if !ok || !jsonEqual(ov, v) {
			out = append(out, k)
		}
	}
	for k := range old {
		if _, ok := next[k]; !ok {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}

func jsonEqual(a, b any) bool {
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	return string(ja) == string(jb)
}

func checkDocPath(p string) error {
	segs := strings.Split(strings.Trim(p, "/"), "/")
	if len(segs) < 2 || len(segs)%2 != 0 || slices.Contains(segs, "") {
		return fmt.Errorf("%w: %q is not a document path", ErrBadInput, p)
	}
	return nil
}

// ParseVersion reads an If-Match style version: "" means any.
func ParseVersion(s string) (uint64, error) {
	s = strings.Trim(s, `"`)
	if s == "" || s == "*" {
		return commitlog.Any, nil
	}
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%w: bad version %q", ErrBadInput, s)
	}
	return v, nil
}

// Status maps an error to an HTTP status.
func Status(err error) int {
	switch {
	case errors.Is(err, ErrBadInput):
		return http.StatusBadRequest
	case errors.Is(err, ErrUnauthenticated):
		return http.StatusUnauthorized
	case errors.Is(err, ErrDenied):
		return http.StatusForbidden
	case errors.Is(err, ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, ErrConflict):
		return http.StatusConflict
	case errors.Is(err, ErrNotLatest):
		return http.StatusServiceUnavailable
	case errors.Is(err, event.ErrTooDeep):
		return http.StatusUnprocessableEntity
	}
	return http.StatusInternalServerError
}
