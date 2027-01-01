// Package dataapi is the Flyerbase Data API: single documents and queries.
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
	"log/slog"
	"maps"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/nulchar"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/query"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
	"github.com/ns-consult/flyerbase/internal/share"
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
	Log *commitlog.Log
	// Shards, if set, is the database's sharded commit log (ADR-0013) and
	// takes the place of Log. Batches and transactions must stay in one
	// shard. Every replica must use the same shard count.
	Shards *commitlog.Sharded
	Store  *projection.Store
	Rules  Authorizer
	// Types maps a top-level collection to its Cedar entity type, such as
	// "posts" -> "Post". The key "*" gives the type of every collection not
	// named (for a test ruleset that is open to anything). Other collections
	// without a type can only be reached by rules that do not mention the
	// resource's attributes, which in practice means they are closed.
	Types map[string]string
	// Firestore, if set, is the manifest of a ruleset imported from
	// Firestore Security Rules (docs/rules-firestore.md). It replaces Types:
	// each document path maps to the entity type of its match statement,
	// and requests carry both the stored and the proposed document.
	Firestore *firestore.Manifest
	// Manifests, if set, are those of the rulesets that Rules decides with
	// now, for rules that change while the API runs. Until the first is known,
	// Firestore stands in for the live ruleset's.
	Manifests *Manifests
	// manifestID names Firestore in a copy of the API that shapes one question
	// to the rules (shaped). Without Manifests there is none.
	manifestID string
	// Source is the CloudEvents source of events this API writes.
	Source string
	// Domain gives creates in a collection a domain event type instead of
	// document.v1.created, chosen by a field of the new document. The
	// event still carries the document, so projections are unaffected.
	// See ApprovalEvents.
	Domain map[string]DomainEvents
	// ReadWait bounds how long a read waits for minVersion. Default 2 s.
	ReadWait time.Duration
	// Indexes are the declared composite indexes. A query that needs one
	// that is missing is rejected, unless AllowUnindexed is set.
	Indexes        []query.Index
	AllowUnindexed bool
	// IndexesNow, if set, takes the place of Indexes: the file can change.
	IndexesNow func() []query.Index
	// TrustQueryFilters skips the per-document list check on query results
	// when the rules filter was applied. Off by default: the check is
	// defense in depth against a translation that is wider than the rule.
	TrustQueryFilters bool
	// Verifier and TrustPayloadHeader configure caller.Authenticator.
	Verifier           caller.TokenVerifier
	TrustPayloadHeader bool
	// AppCheck and RequireAppCheck check Firebase App Check tokens (see
	// caller.Authenticator).
	AppCheck        caller.AppCheckVerifier
	RequireAppCheck bool
	// Live, if set, gives users' current roles and disabled flag from the
	// identity stream, in place of the token's (internal/liveauth).
	Live caller.LiveDirectory
	// Activity, if set, is touched on every API request, so a hibernated
	// projection database wakes on demand (internal/hibernate).
	Activity interface{ Touch(context.Context) }
	// Vectors, if set, serves POST /v1/search over the vector indexes.
	Vectors *Search
	// Governance stamps sensitivity and purpose on the document events of
	// each listed collection (from data product contracts).
	Governance map[string]Governance
	// Shares are the collections this project environment shares with
	// others (ADR-0019). Their callers may only read a shared top-level
	// collection; the rules still decide each read.
	Shares *share.Live
	// SharedVerifier returns the token verifier for a grantee's issuer and
	// audience. Required with Shares; it should cache, since it is called
	// for every request with a token the API's own Verifier refuses.
	SharedVerifier func(share.Grantee) caller.TokenVerifier
}

// Principal is the caller, as verified at the edge and again here.
type Principal = caller.Principal

// Errors the HTTP layer maps to status codes.
var (
	ErrNotFound        = errors.New("not found")
	ErrDenied          = errors.New("permission denied")
	ErrConflict        = commitlog.ErrConflict
	ErrBadInput        = errors.New("bad request")
	ErrNotLatest       = projection.ErrNotCaughtUp
	ErrUnauthenticated = caller.ErrUnauthenticated
	// ErrUnavailable is a projection database that can't be reached, such
	// as one that is hibernated and waking. Callers retry.
	ErrUnavailable = errors.New("projection database unavailable")
	// ErrUnknownOutcome is a write that may or may not have committed (its
	// acknowledgement was lost and the check that followed failed too).
	// Read the document back before retrying it.
	ErrUnknownOutcome = commitlog.ErrUnknownOutcome
	// ErrBusy is a write refused because the commit log could not take it:
	// another to the same document was still being replicated, say, or the
	// log had no leader. Nothing was written; retrying it is safe.
	ErrBusy = commitlog.ErrBusy
	// ErrFull is a write refused because the commit log's storage is full.
	// Nothing was written; writes work again once storage is freed.
	ErrFull = commitlog.ErrFull
	// ErrNotCommitted is a write that certainly did not commit, such as one
	// without a precondition that ran out of time or tries while concurrent
	// writes kept moving its document. Retrying it is safe.
	ErrNotCommitted = errors.New("not committed")
)

// RetryAfter is the Retry-After, in seconds, of an ErrUnavailable reply:
// about how long a hibernated database takes to start.
const RetryAfter = 15

// Unavailable reports whether err means the projection database, or a
// document that the rules need, can't be reached at all, as opposed to a
// failing query.
func Unavailable(err error) bool {
	var ce *pgconn.ConnectError
	var pe *pgconn.PgError
	if errors.As(err, &pe) && (pe.Code == "57P01" || pe.Code == "57P02" || pe.Code == "57P03") {
		return true // it stopped under the query, or is starting
	}
	return errors.Is(err, ErrUnavailable) || errors.Is(err, rules.ErrUnavailable) || errors.As(err, &ce) || errors.Is(err, syscall.ECONNREFUSED)
}

// Doc is a document as the API returns it.
type Doc struct {
	Path    string         `json:"path"`
	Data    map[string]any `json:"data"`
	Version uint64         `json:"version"`
	// CreateTime and UpdateTime are when the document was created and last
	// changed: the times of those events. CreateTime is absent when it is
	// not known (a projection started after the document was created).
	CreateTime *time.Time `json:"createTime,omitempty"`
	UpdateTime *time.Time `json:"updateTime,omitempty"`
	// Types names the Firestore types of values in Data that are not
	// plain JSON (ADR-0016), by field path; absent when there are none.
	Types map[string]string `json:"types,omitempty"`
	// Distance is the document's in a nearest query, "NaN" if it has none.
	Distance any `json:"distance,omitempty"`
}

// WriteResult is returned by every write.
type WriteResult struct {
	Path     string `json:"path"`
	Version  uint64 `json:"version"`
	EventID  string `json:"eventId"`
	Revision string `json:"rulesetRevision"`
	// UpdateTime is the write's commit time, the event's time.
	UpdateTime time.Time `json:"updateTime,omitzero"`
	// TransformResults has each transform's result, in order: the field's
	// new value, or null for arrayUnion and arrayRemove.
	TransformResults []any `json:"transformResults,omitempty"`
}

// Get reads a document. If minVersion > 0 the read waits until the
// projection has applied at least that version (read-your-writes).
func (a *API) Get(ctx context.Context, p Principal, docPath string, minVersion uint64) (_ Doc, err error) {
	ctx, span := tracer.Start(ctx, "dataapi.get", trace.WithAttributes(attribute.String("flyerbase.path", docPath)))
	defer func() { endSpan(span, err) }()
	if err := checkDocPath(docPath); err != nil {
		return Doc{}, err
	}
	// Before the read, so a caller from another project can't tell which
	// documents exist outside what is shared with it.
	if err := a.sharedGate(p, "get", docPath); err != nil {
		return Doc{}, err
	}
	if minVersion > 0 {
		if err := a.waitFor(ctx, minVersion); err != nil {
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
	if err := a.authorize(withDocTypes(ctx, d.Types, nil), p, "get", docPath, d.Data, nil); err != nil {
		return Doc{}, err
	}
	return Doc{Path: docPath, Data: d.Data, Version: a.apiVersion(docPath, d.Seq), CreateTime: d.CreateTime, UpdateTime: d.UpdateTime, Types: d.Types}, nil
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
// mask but absent from data is removed. Mask entries may be dotted paths
// into nested maps.
func (a *API) Update(ctx context.Context, p Principal, docPath string, data map[string]any, mask []string, ifVersion uint64, tp string) (WriteResult, error) {
	if len(mask) == 0 {
		mask = topFields(data)
	}
	return a.write(ctx, p, docPath, writeOp{kind: event.DocumentUpdated, data: data, mask: mask, expect: ifVersion, traceparent: tp})
}

// Delete removes a document.
func (a *API) Delete(ctx context.Context, p Principal, docPath string, ifVersion uint64, tp string) (WriteResult, error) {
	return a.write(ctx, p, docPath, writeOp{kind: event.DocumentDeleted, expect: ifVersion, traceparent: tp})
}

// Erase removes a document for erasure (ADR-0014): it appends
// document.v1.erased, which carries no data, not even the last fields, and
// which every consumer treats as a delete. Only operators and the system
// (the erasure job) may erase, and the rules are not asked: erasure is an
// obligation, not a user's request. ifVersion guards against a concurrent
// write, as for Delete; Any erases whatever is there.
func (a *API) Erase(ctx context.Context, p Principal, docPath string, ifVersion uint64) (WriteResult, error) {
	if p.AuthType != event.AuthOperator && p.AuthType != event.AuthSystem {
		return WriteResult{}, fmt.Errorf("%w: only operators and the erasure job may erase", ErrDenied)
	}
	return a.write(ctx, p, docPath, writeOp{kind: event.DocumentErased, expect: ifVersion})
}

// writeTime is the time of a write made now, in microseconds. Imported rules
// that this process asks itself share their clock with it.
func (a *API) writeTime() time.Time {
	now := time.Now
	if eng, ok := a.Rules.(*rules.Engine); ok && a.Firestore != nil {
		now = eng.Now
	}
	return now().UTC().Truncate(time.Microsecond)
}

type writeOp struct {
	// at is the write's time; zero means now.
	at time.Time
	// rulesFirst asks an imported ruleset before it answers that a
	// precondition doesn't hold.
	rulesFirst bool
	// latest reads the document from the log's leader (Log.Latest) rather
	// than any replica, for a retry after a conflict.
	latest     bool
	kind       string
	data       map[string]any
	mask       []string
	transforms []Transform
	// types is the write's type map (ADR-0016).
	types  map[string]string
	expect uint64
	// ifUpdateTime is BatchWrite.IfUpdateTime.
	ifUpdateTime *time.Time
	traceparent  string
	// dry stops before the rules: prepared.next is then the document as
	// the write leaves it, for rules that look at the finished batch.
	dry bool
}

// opMerge writes the fields in mask, as an update does, creating the
// document when it does not exist (Firestore's set with merge).
const opMerge = "merge"

func (a *API) write(ctx context.Context, p Principal, docPath string, op writeOp) (_ WriteResult, err error) {
	ctx, span := tracer.Start(ctx, "dataapi.write", trace.WithAttributes(
		attribute.String("flyerbase.path", docPath), attribute.String("flyerbase.op", op.kind)))
	defer func() { endSpan(span, err) }()
	l, err := a.log(docPath)
	if err != nil {
		return WriteResult{}, err
	}
	key := keyFrom(ctx)
	if err := checkKey(p, key); err != nil {
		return WriteResult{}, err
	}
	msgID := ""
	if key != "" {
		msgID = keyedMsgID(p, key, 0)
	}
	fail := func(err error) (WriteResult, error) {
		if key == "" {
			return WriteResult{}, err
		}
		r, ok, err := a.settled(ctx, l, docPath, msgID, op.transforms, err)
		if ok {
			span.SetAttributes(attribute.Bool("flyerbase.idempotent_repeat", true))
			return r, nil
		}
		return WriteResult{}, err
	}
	var w prepared
	var seq uint64
	for attempt := 0; ; attempt++ {
		if w, err = a.prepare(ctx, p, docPath, op); err != nil {
			return fail(err)
		}
		switch {
		case w.same:
			seq, err = w.version, a.unmoved(ctx, []commitlog.Read{{Path: docPath, Version: w.version}})
		case msgID != "":
			seq, err = l.AppendKeyed(ctx, docPath, w.version, w.ev, msgID)
		default:
			seq, err = l.Append(ctx, docPath, w.version, w.ev)
		}
		// The append's precondition is the version prepare read, which a
		// concurrent write can move. Read again and rebuild the event. If
		// the caller asked for the version that is gone, prepare says so,
		// and names the one that the document is at now.
		if errors.Is(err, ErrConflict) {
			if rebuildWait(ctx, attempt) {
				op.latest = true
				continue
			}
			if op.expect == commitlog.Any {
				// Out of time or tries: the caller set no precondition, so
				// this isn't a conflict. The refused append wrote nothing.
				err = notCommitted(ctx, docPath+" kept changing under concurrent writes")
				if ctx.Err() != nil {
					return WriteResult{}, err
				}
			}
		}
		if err != nil {
			return fail(err)
		}
		break
	}
	if msgID != "" && w.same {
		// Nothing changes, perhaps because an earlier attempt committed.
		if r, err := fail(errRepeat); !errors.Is(err, errRepeat) {
			return r, err
		}
	}
	if msgID != "" && !w.same {
		// A repeat of a write that committed gets the first one's sequence
		// back from the log, not a new commit.
		stored, err := l.Event(ctx, seq)
		if err != nil {
			return WriteResult{}, fmt.Errorf("%w: %w", ErrUnknownOutcome, err)
		}
		if stored.ID != w.ev.ID {
			span.SetAttributes(attribute.Bool("flyerbase.idempotent_repeat", true))
			return a.storedResult(ctx, l, docPath, seq, op.transforms)
		}
	}
	seq = a.apiVersion(docPath, seq)
	span.SetAttributes(attribute.Int64("flyerbase.version", int64(seq)), attribute.String("flyerbase.event_id", w.ev.ID))
	return WriteResult{Path: docPath, Version: seq, EventID: w.ev.ID, Revision: w.revision, UpdateTime: w.ev.Time, TransformResults: w.results}, nil
}

// unmoved fails with ErrConflict unless every document is still at the
// version read, by the log's leader. As versions only grow, they all were
// at once, when the first was asked about.
func (a *API) unmoved(ctx context.Context, reads []commitlog.Read) error {
	return each(ctx, reads, func(ctx context.Context, _ int, r commitlog.Read) error {
		l, err := a.log(r.Path)
		if err != nil {
			return err
		}
		_, seq, _, err := l.Latest(ctx, r.Path)
		if err != nil {
			return err
		}
		if seq != r.Version {
			return versionConflict(r.Path, a.apiVersion(r.Path, seq), "%s changed during the write", r.Path)
		}
		return nil
	})
}

// prepared is an authorized write, ready to append.
type prepared struct {
	path string
	ev   *event.Event
	// same is a write that changes neither the document nor its types. It
	// isn't appended: ev is the document's current event, at version, and
	// the write holds if the log's leader says it still is (unmoved).
	same     bool
	version  uint64 // the document's current log sequence, the append's precondition
	revision string
	results  []any // the transforms' results
	// next is the document as the write leaves it (nil: deleted), for a
	// dry run. nextTypes is its type map (ADR-0016).
	next      map[string]any
	nextTypes map[string]string
}

// prepare reads the document's current state from the log, checks the
// version precondition, builds the event and asks the rules.
func (a *API) prepare(ctx context.Context, p Principal, docPath string, op writeOp) (prepared, error) {
	if tp := telemetry.TraceParent(ctx); tp != "" {
		// Consumers of the event continue this trace.
		op.traceparent = tp
	}
	if err := checkDocPath(docPath); err != nil {
		return prepared{}, err
	}
	l, err := a.log(docPath)
	if err != nil {
		return prepared{}, err
	}
	read := l.Current
	if op.latest {
		read = l.Latest
	}
	cur, seq, exists, err := read(ctx, docPath)
	if err != nil {
		return prepared{}, err
	}
	version := a.apiVersion(docPath, seq)
	// Version 0 means "does not exist", which a deleted document satisfies
	// too: its version is the delete's, which readers never see.
	missingOK := op.expect == 0 && !exists
	otherTime := func() bool {
		return op.ifUpdateTime != nil && (!exists || !cur.Time.Truncate(time.Microsecond).Equal(op.ifUpdateTime.Truncate(time.Microsecond)))
	}
	if (op.expect != commitlog.Any && op.expect != version && !missingOK || otherTime()) && !op.latest {
		// Current may come from a follower that has not seen the write the
		// client took ifVersion from. Ask the leader before refusing.
		if cur, seq, exists, err = l.Latest(ctx, docPath); err != nil {
			return prepared{}, err
		}
		version = a.apiVersion(docPath, seq)
		missingOK = op.expect == 0 && !exists
	}
	// In a batch under an imported ruleset the rules come before a precondition
	// that doesn't hold, as in Firestore, so that the answer tells nobody more than
	// the rules do. unmet waits until they have allowed the write.
	var unmet error
	refuse := func(err error) error {
		if a.Firestore == nil || !op.rulesFirst {
			return err
		}
		if unmet == nil {
			unmet = err
		}
		return nil
	}
	if op.expect != commitlog.Any && op.expect != version && !missingOK {
		if err := refuse(versionConflict(docPath, version, "%s is at version %d, not %d", docPath, version, op.expect)); err != nil {
			return prepared{}, err
		}
	}
	if otherTime() {
		if err := refuse(versionConflict(docPath, version, "%s wasn't updated last at %s", docPath, op.ifUpdateTime.Format(time.RFC3339Nano))); err != nil {
			return prepared{}, err
		}
	}
	var old map[string]any
	var oldTypes map[string]string
	if exists {
		dd, err := cur.Document()
		if err != nil {
			return prepared{}, err
		}
		old, oldTypes = dd.New, dd.Types
	}

	if err := checkTransforms(op.transforms, op.mask); err != nil {
		return prepared{}, err
	}
	typ, action, next, mask := op.kind, "", map[string]any(nil), op.mask
	switch op.kind {
	case event.DocumentCreated:
		action, next = "create", op.data
		if exists {
			if err := refuse(fmt.Errorf("%w: %s already exists", ErrConflict, docPath)); err != nil {
				return prepared{}, err
			}
		}
	case "set":
		if exists {
			typ, action, next = event.DocumentUpdated, "update", op.data
			mask = changedFields(old, op.data)
		} else {
			typ, action, next = event.DocumentCreated, "create", op.data
		}
	case event.DocumentUpdated:
		action, next = "update", maps.Clone(old)
		if !exists {
			if err := refuse(ErrNotFound); err != nil {
				return prepared{}, err
			}
			next = map[string]any{}
		}
		applyMask(next, op.data, mask)
	case opMerge:
		typ, action, next = event.DocumentUpdated, "update", maps.Clone(old)
		if !exists {
			typ, action, next = event.DocumentCreated, "create", map[string]any{}
		}
		applyMask(next, op.data, mask)
	case event.DocumentDeleted:
		if !exists {
			if err := refuse(ErrNotFound); err != nil {
				return prepared{}, err
			}
		}
		action = "delete"
	case event.DocumentErased:
		if !exists {
			return prepared{}, ErrNotFound
		}
		// No old fields: the point is that the log stops holding them.
		action, old = "erase", nil
	}

	// Transforms apply last, at the event's time, to the proposed document.
	// Microseconds, as Postgres keeps times and Firestore reports them, so
	// a write's result, its document and its server timestamps agree.
	// A batch has one time for all its writes.
	now := op.at
	if now.IsZero() {
		now = a.writeTime()
	}
	// A document's times go up with its versions, also if the replica that wrote
	// it last has a clock that is ahead of this one's.
	if cur != nil && !now.After(cur.Time) {
		now = cur.Time.Truncate(time.Microsecond).Add(time.Microsecond)
	}
	var results []any
	var doubles []string
	if len(op.transforms) > 0 {
		if next == nil {
			return prepared{}, fmt.Errorf("%w: a %s takes no transforms", ErrBadInput, action)
		}
		if action == "create" {
			next = maps.Clone(next)
		}
		masked := op.kind == event.DocumentUpdated || op.kind == opMerge
		results, doubles = applyTypedTransforms(next, func(segs []string) string {
			return typeBefore(segs, masked, oldTypes, op.types, op.mask)
		}, op.types, op.transforms, now)
	}
	var types map[string]string
	if next != nil {
		for f, v := range next {
			if nulchar.In(f) || nulchar.In(v) {
				return prepared{}, fmt.Errorf("%w: field %q holds a NUL character, which Flyerbase can't store", ErrBadInput, f)
			}
		}
		tk := "update"
		if op.kind == "set" || op.kind == event.DocumentCreated {
			tk = "create"
		}
		if err := query.CheckEntries(a.indexes(), docPath, next); err != nil {
			return prepared{}, err
		}
		if types, err = nextTypes(tk, oldTypes, op.types, op.mask, op.transforms); err != nil {
			return prepared{}, err
		}
		for _, k := range doubles {
			if types == nil {
				types = map[string]string{}
			}
			types[k] = TypeDouble
		}
		if err := checkTypes(next, types); err != nil {
			return prepared{}, err
		}
		next = roundDoubles(next, types)
	} else if len(op.types) > 0 {
		return prepared{}, fmt.Errorf("%w: a %s takes no types", ErrBadInput, action)
	}
	switch {
	case op.kind == "set" && action == "update":
		mask = changedFields(old, next)
		// A set that only changes a value's type changes the document.
		for _, f := range typeChanges(oldTypes, types) {
			if !slices.Contains(mask, f) {
				mask = append(mask, f)
			}
		}
	case action == "update":
		mask = topLevel(mask, op.transforms)
	}

	// Create authorizes the proposed document; update and delete authorize
	// the current one, with the update mask in context. Firestore rulesets
	// see both.
	subjectDoc := old
	if action == "create" {
		subjectDoc = next
	}
	fsOld, fsNext := old, next
	if action == "delete" || action == "erase" {
		fsNext = nil
	}
	var rctx map[string]any
	if action == "update" {
		m := make([]any, len(mask))
		for i, f := range mask {
			m[i] = f
		}
		rctx = map[string]any{"updateMask": m}
	}
	if c, ok := CauseFrom(ctx); ok && c.ApprovalID != "" {
		if rctx == nil {
			rctx = map[string]any{}
		}
		rctx["approval"] = c.ApprovalID
		// A rules service from before ruledata.Loader reads the approval
		// from the projection, which can lag the log: a function reacting to
		// approval.v1.granted writes within milliseconds of it. Wait for the
		// approval to be projected so a real approval is never denied as
		// missing while the services are being upgraded.
		if err := a.awaitApproval(ctx, c.ApprovalID); err != nil {
			return prepared{}, err
		}
	}
	if op.dry {
		return prepared{path: docPath, next: rules.WithDoubles(fsNext, types), nextTypes: types}, nil
	}
	var dec rules.Decision
	if action != "erase" { // Erase checked the caller; the rules have no say
		if dec, err = a.decideDoc(withWriteTime(withDocTypes(ctx, oldTypes, types), now), p, action, docPath, subjectDoc, fsOld, fsNext, rctx); err != nil {
			return prepared{}, err
		}
	}

	if unmet != nil {
		return prepared{}, unmet
	}

	if action == "update" && len(changedFields(old, next)) == 0 && maps.Equal(oldTypes, types) {
		return prepared{path: docPath, ev: cur, same: true, version: seq, revision: dec.Revision, results: results}, nil
	}

	if err := checkDocumentSize(docPath, next, types); err != nil {
		return prepared{}, err
	}
	ev, err := event.New(typ, "documents/"+docPath, event.Origin{
		Source: a.Source, AuthType: p.AuthType, AuthID: p.ID, TraceParent: op.traceparent,
		OnBehalfOf: p.OnBehalfOf, AgentRevision: p.AgentRev, FunctionRevision: p.FunctionRev, Sensitivity: event.Internal,
	}, event.DocumentData{Old: old, New: next, UpdateMask: mask, Types: types})
	if err != nil {
		return prepared{}, fmt.Errorf("%w: %w", ErrBadInput, err)
	}
	ev.Time = now
	ev.RulesetRevision = dec.Revision
	ev.PartitionKey = docPath
	a.govern(ev, docPath)
	if err := applyCause(ctx, p, ev); err != nil {
		return prepared{}, err
	}
	if typ == event.DocumentCreated {
		a.domain(ev, docPath, next)
	}
	return prepared{path: docPath, ev: ev, version: seq, revision: dec.Revision, results: results}, nil
}

func (a *API) authorize(ctx context.Context, p Principal, action, docPath string, doc map[string]any, rctx map[string]any) error {
	_, err := a.decide(ctx, p, action, docPath, doc, rctx)
	return err
}

func (a *API) decide(ctx context.Context, p Principal, action, docPath string, doc map[string]any, rctx map[string]any) (rules.Decision, error) {
	return a.decideDoc(ctx, p, action, docPath, doc, doc, nil, rctx)
}

// decideDoc decides with doc as the resource, or, for a Firestore ruleset,
// with the stored document old and the proposed document next.
// typeOf is the Cedar entity type of top-level collection coll: its own,
// or the default under "*".
func (a *API) typeOf(coll string) (string, bool) {
	if typ, ok := a.Types[coll]; ok {
		return typ, true
	}
	typ, ok := a.Types[anyCollection]
	return typ, ok
}

// anyCollection is the Types key for every collection without its own.
const anyCollection = "*"

func (a *API) decideDoc(ctx context.Context, p Principal, action, docPath string, doc, old, next map[string]any, rctx map[string]any) (rules.Decision, error) {
	if err := a.sharedGate(p, action, docPath); err != nil {
		return rules.Decision{}, err
	}
	if a.Firestore != nil {
		return a.decideFirestore(ctx, p, action, docPath, old, next, rctx)
	}
	r, err := a.ruleRequest(action, docPath, doc, rctx)
	if err != nil {
		return rules.Decision{}, err
	}
	d, err := caller.Decide(ctx, a.Rules, p, r)
	if err != nil {
		if rules.IsBadInput(err) {
			return d, fmt.Errorf("%w: document does not match the %s schema: %w", ErrBadInput, r.Resource.Type, err)
		}
		return d, err
	}
	if !d.Allow {
		return d, ErrDenied
	}
	return d, nil
}

// ruleRequest is the question to the rules about one document, without its
// subject.
func (a *API) ruleRequest(action, docPath string, doc, rctx map[string]any) (rules.Request, error) {
	coll := strings.SplitN(docPath, "/", 2)[0]
	typ, ok := a.typeOf(coll)
	if !ok {
		return rules.Request{}, fmt.Errorf("%w: no rules cover collection %q", ErrDenied, coll)
	}
	if doc == nil {
		doc = map[string]any{}
	}
	return rules.Request{
		Action:   action,
		Resource: rules.Ref{Type: typ, ID: path.Base(docPath), Properties: doc, Parents: []rules.Ref{{Type: "Collection", ID: coll}}},
		Context:  rctx,
	}, nil
}

// mayList says for each of docs whether p may list it, as authorize does
// for one, but asks the rules about all of them at once. Its error is one
// that ends the query, never ErrDenied. group is the collection group that
// the query is on, if it is on one.
func (a *API) mayList(ctx context.Context, p Principal, group string, docs []projection.Doc, rctx map[string]any) ([]bool, error) {
	if a.Firestore != nil {
		return a.mayListImported(ctx, p, group, docs, rctx)
	}
	may := make([]bool, len(docs))
	var asked []int
	var rs []rules.Request
	for i, d := range docs {
		err := a.sharedGate(p, "list", d.Path)
		var r rules.Request
		if err == nil {
			r, err = a.ruleRequest("list", d.Path, d.Data, rctx)
		}
		if errors.Is(err, ErrDenied) {
			continue
		}
		if err != nil {
			return nil, err
		}
		asked, rs = append(asked, i), append(rs, r)
	}
	ds, err := caller.DecideAll(ctx, a.Rules, p, rs)
	if rules.IsBadInput(err) {
		return nil, fmt.Errorf("%w: a document does not match its schema: %w", ErrBadInput, err)
	}
	if err != nil {
		return nil, err
	}
	for n, i := range asked {
		may[i] = ds[n].Allow
	}
	return may, nil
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

// maxDocPath keeps a path well under what a Postgres index entry can hold,
// also in an index that holds the collection beside it.
const maxDocPath = 1024

func checkDocPath(p string) error {
	segs := strings.Split(strings.Trim(p, "/"), "/")
	if len(segs) < 2 || len(segs)%2 != 0 || slices.Contains(segs, "") {
		return fmt.Errorf("%w: %q is not a document path", ErrBadInput, p)
	}
	if len(p) > maxDocPath {
		return fmt.Errorf("%w: a document path is at most %d bytes", ErrBadInput, maxDocPath)
	}
	if nulchar.In(p) {
		return fmt.Errorf("%w: %q holds a NUL character, which Flyerbase can't store", ErrBadInput, p)
	}
	// In a URL a path can hold any bytes, such as %FF.
	if !utf8.ValidString(p) {
		return fmt.Errorf("%w: %q isn't UTF-8, and Flyerbase can't store anything else", ErrBadInput, p)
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
	case errors.Is(err, ErrBadInput), errors.Is(err, query.ErrInvalid):
		return http.StatusBadRequest
	case errors.Is(err, ErrUnauthenticated):
		return http.StatusUnauthorized
	case errors.Is(err, ErrDenied):
		return http.StatusForbidden
	case errors.Is(err, ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, ErrConflict):
		return http.StatusConflict
	case errors.Is(err, ErrNotLatest), errors.Is(err, ErrNotCommitted), Unavailable(err):
		return http.StatusServiceUnavailable
	case errors.Is(err, ErrUnknownOutcome), errors.Is(err, context.DeadlineExceeded):
		// The request timed out; for a write, it may have committed.
		return http.StatusGatewayTimeout
	case errors.Is(err, ErrBusy):
		// Also after it: refused now, but an earlier attempt may stand.
		return http.StatusServiceUnavailable
	case errors.Is(err, ErrFull):
		// After the unknown-outcome case: an earlier attempt that went
		// unanswered may still have committed.
		return http.StatusInsufficientStorage
	case errors.Is(err, commitlog.ErrTooLarge):
		return http.StatusBadRequest
	case errors.Is(err, event.ErrTooDeep):
		return http.StatusUnprocessableEntity
	}
	return http.StatusInternalServerError
}

// QueryRequest is a structured query, optionally waiting for a version the
// caller has already written.
type QueryRequest struct {
	query.Query
	MinVersion uint64 `json:"minVersion,omitempty"`
	// Consistency "strong" waits for every write committed before the
	// query (see WaitStrong); "" or "eventual" reads the projection as is.
	Consistency string `json:"consistency,omitempty"`
	// MinPositions is an earlier result's Positions, to read at least that.
	MinPositions []uint64 `json:"minPositions,omitempty"`
	// Whole is the query that this one reads a page of, if it isn't one by
	// itself. The rules see its limit and offset.
	Whole *WholeQuery `json:"whole,omitempty"`
}

// WholeQuery is a query that is read in pages.
type WholeQuery struct {
	Limit  int `json:"limit,omitempty"`  // 0: every match
	Offset int `json:"offset,omitempty"` // how many matches the reader skips
}

// asked is what the rules see of the query that r reads, whose page is limit long.
func (r QueryRequest) asked(limit int) (ruleQuery, error) {
	w := r.Whole
	if w == nil {
		if r.Cap > 0 && r.Limit == 0 {
			limit = 0
		}
		return ruleQuery{limit: limit}, nil
	}
	switch {
	case w.Limit < 0 || w.Offset < 0:
		return ruleQuery{}, fmt.Errorf("%w: whole.limit and whole.offset can't be negative", ErrBadInput)
	case w.Limit > 0 && limit > w.Limit+w.Offset:
		return ruleQuery{}, fmt.Errorf("%w: the page's limit, %d, is more than the whole query reads", ErrBadInput, limit)
	}
	return ruleQuery{limit: w.Limit, offset: w.Offset}, nil
}

// QueryResult is one page of results.
type QueryResult struct {
	Documents []Doc `json:"documents"`
	// ReadAt is the log sequence the results are consistent with.
	ReadAt uint64 `json:"readAt"`
	// Positions are, on a sharded database, the sequence of each shard's
	// log that the results are consistent with.
	Positions  []uint64 `json:"positions,omitempty"`
	NextCursor string   `json:"nextCursor,omitempty"`
	// OmittedRules lists permit rules that could not be turned into a
	// filter. Documents that only those rules would allow are missing.
	OmittedRules []string `json:"omittedRules,omitempty"`
}

// Query runs a structured query over a collection.
//
// When the rules engine can plan (see Planner), the query is intersected
// with what the rules allow, so callers do not restate the rules. Each
// result is still checked against the `list` rule unless TrustQueryFilters
// is set. Without a planner, as in Firestore, a query that would return a
// document the caller may not list is rejected.
func (a *API) Query(ctx context.Context, p Principal, r QueryRequest) (_ QueryResult, err error) {
	ctx, span := tracer.Start(ctx, "dataapi.query", trace.WithAttributes(
		attribute.String("flyerbase.collection", r.Collection), attribute.String("flyerbase.collection_group", r.CollectionGroup)))
	defer func() { endSpan(span, err) }()
	if err := checkConsistency(r.Consistency); err != nil {
		return QueryResult{}, err
	}
	if r.Consistency == ConsistencyStrong {
		if err := a.WaitStrong(ctx, ""); err != nil {
			return QueryResult{}, err
		}
	}
	if r.MinVersion > 0 {
		if err := a.waitFor(ctx, r.MinVersion); err != nil {
			return QueryResult{}, err
		}
	}
	if err := a.waitForPositions(ctx, r.MinPositions); err != nil {
		return QueryResult{}, err
	}
	q, err := r.Normalize()
	if err != nil {
		return QueryResult{}, fmt.Errorf("%w: %w", ErrBadInput, err)
	}
	if err := a.sharedQueryGate(p, q.Collection, q.CollectionGroup); err != nil {
		return QueryResult{}, err
	}
	if err := a.current().groupGate(q.CollectionGroup); err != nil {
		return QueryResult{}, err
	}
	if !a.AllowUnindexed {
		if err := query.CheckIndexes(q, a.indexes()); err != nil {
			return QueryResult{}, err
		}
	}
	// Rules see the page size as context.limit, like request.query.limit.
	// A query for every match (Cap without a limit) has none, as in
	// Firestore.
	asked, err := r.asked(q.Limit)
	if err != nil {
		return QueryResult{}, err
	}
	rctx := map[string]any{}
	asked.into(rctx)
	var rf rulesFilter
	pl, filtered := a.Rules.(Planner)
	if filtered {
		planCtx := ctx
		if !a.TrustQueryFilters {
			planCtx = withEachChecked(ctx)
		}
		if q.IsGroup() {
			rf, err = a.planGroupFilter(planCtx, pl, p, q.CollectionGroup, asked)
		} else {
			rf, err = a.planCollection(planCtx, pl, p, q.Collection, asked)
		}
		if err != nil {
			return QueryResult{}, err
		}
	}
	res, err := a.queryStore().Query(ctx, q, rf.pred)
	if err != nil {
		return QueryResult{}, err
	}
	out := QueryResult{Documents: make([]Doc, 0, len(res.Docs)), NextCursor: res.Next, OmittedRules: rf.omitted}
	out.ReadAt, out.Positions = a.readAt(res.ReadAt, res.Shards)
	trusted := filtered && a.TrustQueryFilters
	var may []bool
	if !trusted {
		if may, err = a.mayList(ctx, p, q.CollectionGroup, res.Docs, rctx); err != nil {
			return QueryResult{}, err
		}
	}
	for i, d := range res.Docs {
		if !trusted && !may[i] {
			if !filtered {
				return QueryResult{}, fmt.Errorf("%w: the query can return %s, which the rules do not let you list; add filters that match the rules", ErrDenied, d.Path)
			}
			// The filter let through a document the rules deny: the
			// translation is wider than the rule. Drop it and say so.
			slog.WarnContext(ctx, "query: rules filter returned a denied document", "path", d.Path)
			continue
		}
		doc := Doc{Path: d.Path, Data: d.Data, Version: a.apiVersion(d.Path, d.Seq), CreateTime: d.CreateTime, UpdateTime: d.UpdateTime, Types: d.Types}
		if d.Distance != nil {
			doc.Distance = query.SpellDouble(*d.Distance)
		}
		out.Documents = append(out.Documents, doc)
	}
	span.SetAttributes(attribute.Int("flyerbase.results", len(out.Documents)), attribute.Int64("flyerbase.read_at", int64(out.ReadAt)))
	return out, nil
}

// AggregateRequest is an aggregation over a structured query. The query's
// limit, if set, aggregates only its first that many documents and may be
// above the page limit; without one every matching document counts.
type AggregateRequest struct {
	query.Query
	Aggregations []query.Aggregation `json:"aggregations"`
	MinVersion   uint64              `json:"minVersion,omitempty"`
	// Consistency as in QueryRequest.
	Consistency string `json:"consistency,omitempty"`
	// MinPositions is an earlier result's Positions, to read at least that.
	MinPositions []uint64 `json:"minPositions,omitempty"`
}

// AggregateResult holds one value per aggregation, by alias.
type AggregateResult struct {
	Result map[string]any `json:"result"`
	// ReadAt is the log sequence the result is consistent with, and
	// Positions each shard's, as in QueryResult.
	ReadAt    uint64   `json:"readAt"`
	Positions []uint64 `json:"positions,omitempty"`
	// OmittedRules, as in QueryResult: documents only those rules would
	// allow are not counted.
	OmittedRules []string `json:"omittedRules,omitempty"`
}

// Aggregate computes count, sum and avg aggregations over a structured
// query in the database, as Firestore's aggregation queries.
//
// No document reaches the caller, so results cannot be checked one by one
// against the list rule: the query is narrowed by the rules' filter (see
// Query), and an API whose rules engine cannot plan refuses aggregations.
// The rules see the aggregation's limit as context.limit; without one the
// context has no limit, as request.query.limit is unset in Firestore, so a
// rule that caps list pages also refuses an unlimited count.
func (a *API) Aggregate(ctx context.Context, p Principal, r AggregateRequest) (_ AggregateResult, err error) {
	ctx, span := tracer.Start(ctx, "dataapi.aggregate", trace.WithAttributes(
		attribute.String("flyerbase.collection", r.Collection), attribute.String("flyerbase.collection_group", r.CollectionGroup)))
	defer func() { endSpan(span, err) }()
	if err := checkConsistency(r.Consistency); err != nil {
		return AggregateResult{}, err
	}
	if r.Consistency == ConsistencyStrong {
		if err := a.WaitStrong(ctx, ""); err != nil {
			return AggregateResult{}, err
		}
	}
	if r.MinVersion > 0 {
		if err := a.waitFor(ctx, r.MinVersion); err != nil {
			return AggregateResult{}, err
		}
	}
	if err := a.waitForPositions(ctx, r.MinPositions); err != nil {
		return AggregateResult{}, err
	}
	if _, err := query.CompileAggregate(r.Query, r.Aggregations, "documents", nil); err != nil {
		return AggregateResult{}, fmt.Errorf("%w: %w", ErrBadInput, err)
	}
	asked := ruleQuery{limit: r.Limit}
	q := r.Query
	q.Limit = 1 // validated above; the page limit does not apply
	if q, err = q.Normalize(); err != nil {
		return AggregateResult{}, fmt.Errorf("%w: %w", ErrBadInput, err)
	}
	if err := a.sharedQueryGate(p, q.Collection, q.CollectionGroup); err != nil {
		return AggregateResult{}, err
	}
	if err := a.current().groupGate(q.CollectionGroup); err != nil {
		return AggregateResult{}, err
	}
	if !a.AllowUnindexed {
		if err := query.CheckIndexes(q, a.indexes()); err != nil {
			return AggregateResult{}, err
		}
	}
	pl, ok := a.Rules.(Planner)
	if !ok {
		return AggregateResult{}, fmt.Errorf("%w: aggregations need a rules engine that can plan queries", ErrDenied)
	}
	var rf rulesFilter
	if q.IsGroup() {
		rf, err = a.planGroupFilter(ctx, pl, p, q.CollectionGroup, asked)
	} else {
		rf, err = a.planCollection(ctx, pl, p, q.Collection, asked)
	}
	if err != nil {
		return AggregateResult{}, err
	}
	q.Limit = r.Limit
	if a.Firestore != nil && !a.TrustQueryFilters {
		return a.aggregateAllowed(ctx, p, q, r.Aggregations, rf, asked)
	}
	res, err := a.queryStore().Aggregate(ctx, q, r.Aggregations, rf.pred)
	if err != nil {
		return AggregateResult{}, err
	}
	at, positions := a.readAt(res.ReadAt, res.Shards)
	return AggregateResult{Result: res.Values, ReadAt: at, Positions: positions, OmittedRules: rf.omitted}, nil
}

// aggregateAllowed counts only the documents that the list rules allow.
// A filter for `is string` still finds a timestamp, bytes or a reference,
// which JSON holds as a text; a query drops those when it asks the rules
// again, and a count has to do the same.
func (a *API) aggregateAllowed(ctx context.Context, p Principal, q query.Query, aggs []query.Aggregation, rf rulesFilter, asked ruleQuery) (AggregateResult, error) {
	aggs, err := query.NormalizeAggregations(aggs)
	if err != nil {
		return AggregateResult{}, fmt.Errorf("%w: %w", ErrBadInput, err)
	}
	rctx := map[string]any{}
	asked.into(rctx)
	limit := q.Limit
	page := q
	page.StartAt, page.StartAfter = "", ""
	var docs []projection.Doc
	scanned := 0
	var readAt uint64
	var shards map[int]uint64
	for {
		page.Limit = query.MaxLimit
		if limit > 0 && limit-scanned < page.Limit {
			page.Limit = limit - scanned
		}
		if page.Limit <= 0 {
			break
		}
		res, err := a.queryStore().Query(ctx, page, rf.pred)
		if err != nil {
			return AggregateResult{}, err
		}
		readAt, shards = res.ReadAt, res.Shards
		may, err := a.mayList(ctx, p, q.CollectionGroup, res.Docs, rctx)
		if err != nil {
			return AggregateResult{}, err
		}
		for i, d := range res.Docs {
			scanned++
			if may[i] {
				docs = append(docs, d)
			}
		}
		if res.Next == "" || limit > 0 && scanned >= limit {
			break
		}
		page.StartAfter = res.Next
	}
	at, pos := a.readAt(readAt, shards)
	return AggregateResult{Result: aggregateDocs(docs, aggs), ReadAt: at, Positions: pos, OmittedRules: rf.omitted}, nil
}

func typeKeyOf(field string) string {
	segs, err := query.FieldPath(field)
	if err != nil {
		return field
	}
	return query.FormatTypePath(segs)
}

func aggregateDocs(docs []projection.Doc, aggs []query.Aggregation) map[string]any {
	needField := false
	for _, a := range aggs {
		if a.Field != "" {
			needField = true
			break
		}
	}
	if needField {
		docs = slices.DeleteFunc(slices.Clone(docs), func(d projection.Doc) bool {
			for _, a := range aggs {
				if a.Field == "" {
					continue
				}
				if _, ok := query.Lookup(d.Data, a.Field); !ok {
					return true
				}
			}
			return false
		})
	}
	out := map[string]any{}
	for _, a := range aggs {
		switch a.Op {
		case query.AggCount:
			n := int64(len(docs))
			if a.UpTo > 0 && n > int64(a.UpTo) {
				n = int64(a.UpTo)
			}
			out[a.Alias] = n
		case query.AggSum, query.AggAvg:
			var sum float64
			var exact json.Number
			whole := true
			n := 0
			var acc int64
			for _, d := range docs {
				v, ok := query.Lookup(d.Data, a.Field)
				if !ok {
					continue
				}
				if d.Types[typeKeyOf(a.Field)] == TypeDouble {
					if f, ok := query.ParseDouble(v); ok {
						v = f
					}
				}
				num, ok := rules.NumberOf(v)
				if !ok {
					continue
				}
				n++
				if i, isInt := num.(int64); isInt && whole {
					acc += i
					exact = json.Number(strconv.FormatInt(acc, 10))
					sum += float64(i)
					continue
				}
				whole = false
				f, _ := rules.NumberOf(num)
				switch x := f.(type) {
				case int64:
					sum += float64(x)
				case rules.Double:
					sum += float64(x)
				}
			}
			if a.Op == query.AggAvg {
				if n == 0 {
					out[a.Alias] = nil
				} else {
					out[a.Alias] = query.SpellDouble(sum / float64(n))
				}
				continue
			}
			switch {
			case n == 0:
				out[a.Alias] = json.Number("0")
			case whole:
				out[a.Alias] = exact
			default:
				out[a.Alias] = query.SpellDouble(sum)
			}
		}
	}
	return out
}

func (a *API) readWait() time.Duration {
	if a.ReadWait == 0 {
		return 2 * time.Second
	}
	return a.ReadWait
}

// Allowed decides whether p may perform action on the document at docPath
// with the given data, and returns the ruleset revision that decided. The
// realtime gateway uses it to filter changes. A denial is not an error.
func (a *API) Allowed(ctx context.Context, p Principal, action, docPath string, data map[string]any, rctx map[string]any) (revision string, ok bool, err error) {
	return allowed(a.decide(ctx, p, action, docPath, data, rctx))
}

// WithKinds carries the type map of the document that Allowed is asked about. Imported
// rules go by it to tell a whole number from 7.0, and a text from bytes or a reference.
func WithKinds(ctx context.Context, types map[string]string) context.Context {
	return withDocTypes(ctx, types, nil)
}

// AllowedInQuery is Allowed for a version of a document in the result of query
// q. types is its type map.
func (a *API) AllowedInQuery(ctx context.Context, p Principal, q query.Query, docPath string, data map[string]any, types map[string]string, rctx map[string]any) (revision string, ok bool, err error) {
	return allowed(a.decideList(withDocTypes(ctx, types, nil), p, q.CollectionGroup, docPath, data, rctx))
}

func allowed(d rules.Decision, err error) (revision string, ok bool, _ error) {
	if errors.Is(err, ErrDenied) {
		return d.Revision, false, nil
	}
	if err != nil {
		return "", false, err
	}
	return d.Revision, true, nil
}

// Authenticate returns the caller of an HTTP request, verified as the Data
// API verifies it.
func (a *API) Authenticate(r *http.Request) (Principal, error) { return a.principal(r) }

// VersionConflict is an ErrConflict that knows the document's current
// version in the log. The error reply carries it, so a client retrying a
// transaction can read at least that version instead of a projection that
// has not applied the winning write yet.
type VersionConflict struct {
	Path    string
	Version uint64
	msg     string
}

func (e *VersionConflict) Error() string { return ErrConflict.Error() + ": " + e.msg }
func (e *VersionConflict) Unwrap() error { return ErrConflict }

// MissingError is an ErrNotFound for a batch that deletes documents that aren't
// there. The rules allow all of its writes, and none is done.
type MissingError struct{ Paths []string }

func (e *MissingError) Error() string {
	return ErrNotFound.Error() + ": " + strings.Join(e.Paths, ", ")
}
func (e *MissingError) Unwrap() error { return ErrNotFound }

func versionConflict(path string, version uint64, format string, args ...any) error {
	return &VersionConflict{Path: path, Version: version, msg: fmt.Sprintf(format, args...)}
}
