package dataapi

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	cedar "github.com/cedar-policy/cedar-go/types"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/query"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
)

// fsUID is request.auth.uid for get() paths: the uid as the app sees it.
func fsUID(p Principal) string {
	if p.Delegated() {
		return p.OnBehalfOf
	}
	if p.UID != "" {
		return p.UID
	}
	return p.ID
}

// fsToken is request.auth.token for the values the rules need: the
// caller's claims, and none for the user an agent acts for, who doesn't get
// the agent's claims.
func fsToken(p Principal) map[string]any {
	if p.Delegated() {
		return nil
	}
	return p.Token
}

// withShapedToken is p as the rules are asked about it: with the claims that they
// expect, in the forms that they expect.
func (a *API) withShapedToken(p Principal) Principal {
	p.Token = a.Firestore.ShapeToken(p.Token)
	return p
}

// needsNoRule reports whether p may use the documents that no match statement
// covers, as Firebase's server SDKs do: a workload of this project, unless the
// rules were imported with -no-workloads or before the manifest said so.
func (a *API) needsNoRule(p Principal) bool {
	return a.Firestore.Workloads && p.AuthType == event.AuthWorkload && p.Shared == nil
}

// decideFirestore asks the rules about a document under a ruleset imported
// from Firestore Security Rules.
func (a *API) decideFirestore(ctx context.Context, p Principal, action, docPath string, old, next map[string]any, rctx map[string]any) (rules.Decision, error) {
	types, _ := ctx.Value(typesKey{}).(typesOfDoc)
	op := firestore.Op{Path: docPath, Old: old, Next: next, UID: fsUID(p), Token: fsToken(p), OldTypes: types.old, NextTypes: types.next}
	readTypes := map[string]map[string]string{}
	var failed error
	op.Read = func(path string) (map[string]any, error) {
		if docs, ok := ctx.Value(storedKey{}).(map[string]map[string]any); ok {
			return docs[path], nil
		}
		dd, err := a.storedDoc(ctx, path)
		if err != nil && failed == nil {
			failed = fmt.Errorf("%w: read %s for the rules: %w", rules.ErrUnavailable, path, err)
		}
		readTypes[path] = dd.Types
		return dd.New, err
	}
	op.ReadTypes = func(path string) map[string]string { return readTypes[path] }
	if a.Firestore.UsesAfter() {
		op.After = maps.Clone(afterFrom(ctx))
		if op.After == nil {
			op.After = map[string]map[string]any{}
		}
		switch action {
		case "create", "update", "delete", "erase":
			op.After[docPath] = rules.WithDoubles(next, types.next) // nil on a delete
		}
	}
	res, fctx, err := a.Firestore.Request(op)
	if errors.Is(err, firestore.ErrNoMatch) {
		if a.needsNoRule(p) {
			return rules.Decision{Allow: true}, nil
		}
		return rules.Decision{}, fmt.Errorf("%w: no match statement covers %s", ErrDenied, docPath)
	}
	if err != nil {
		return rules.Decision{}, err
	}
	if failed != nil { // the rules would take the document for one that isn't there
		return rules.Decision{}, failed
	}
	merged := maps.Clone(fctx)
	maps.Copy(merged, rctx)
	d, err := caller.Decide(ctx, a.Rules, a.withShapedToken(p), rules.Request{Action: action, Resource: res, Context: merged, At: writeTimeFrom(ctx)})
	if err != nil {
		if rules.IsBadInput(err) {
			return d, fmt.Errorf("%w: %w", ErrBadInput, err)
		}
		return d, err
	}
	if !d.Allow {
		return d, ErrDenied
	}
	return d, nil
}

// decideFirestoreGroup asks the leading-wildcard matches that open group
// about a document. Each covering match is asked on its own, with its own
// wildcard bindings. A match for the document's place does not decide a
// collection group query.
func (a *API) decideFirestoreGroup(ctx context.Context, p Principal, group, docPath string, old map[string]any, rctx map[string]any) (rules.Decision, error) {
	if !a.Firestore.CoversGroup(group) {
		return rules.Decision{}, fmt.Errorf("%w: no rules cover collection group %s", ErrDenied, group)
	}
	if a.needsNoRule(p) {
		return rules.Decision{Allow: true}, nil
	}
	types, _ := ctx.Value(typesKey{}).(typesOfDoc)
	op := firestore.Op{Path: docPath, Old: old, UID: fsUID(p), Token: fsToken(p), OldTypes: types.old}
	readTypes := map[string]map[string]string{}
	var failed error
	op.Read = func(path string) (map[string]any, error) {
		if docs, ok := ctx.Value(storedKey{}).(map[string]map[string]any); ok {
			return docs[path], nil
		}
		dd, err := a.storedDoc(ctx, path)
		if err != nil && failed == nil {
			failed = fmt.Errorf("%w: read %s for the rules: %w", rules.ErrUnavailable, path, err)
		}
		readTypes[path] = dd.Types
		return dd.New, err
	}
	op.ReadTypes = func(path string) map[string]string { return readTypes[path] }
	asks, err := a.Firestore.AsksGroup(group, op)
	if errors.Is(err, firestore.ErrNoMatch) {
		return rules.Decision{}, fmt.Errorf("%w: no match statement covers collection group %s", ErrDenied, group)
	}
	if err != nil {
		return rules.Decision{}, err
	}
	if failed != nil {
		return rules.Decision{}, failed
	}
	var last rules.Decision
	for _, ask := range asks {
		merged := maps.Clone(ask.Context)
		maps.Copy(merged, rctx)
		d, err := caller.Decide(ctx, a.Rules, a.withShapedToken(p), rules.Request{Action: "list", Resource: ask.Resource, Context: merged})
		if err != nil {
			if rules.IsBadInput(err) {
				return d, fmt.Errorf("%w: %w", ErrBadInput, err)
			}
			return d, err
		}
		if failed != nil {
			return rules.Decision{}, failed
		}
		last = d
		if d.Allow {
			return d, nil
		}
	}
	if last.Revision == "" && len(asks) > 0 {
		return last, ErrDenied
	}
	return last, ErrDenied
}

// firestorePlan is the plan request for a query on collection coll. If it is
// free, no match statement covers the collection and p needs none, so there is
// nothing to ask.
func (a *API) firestorePlan(ctx context.Context, p Principal, top, coll string, limit int) (req rules.PlanRequest, free bool, err error) {
	op, readErr := a.listOp(ctx, p)
	typ, fctx, err := a.Firestore.ListAs(coll, op)
	if errors.Is(err, firestore.ErrNoMatch) && a.needsNoRule(p) {
		if len(a.Firestore.CoveredDocuments(coll)) == 0 {
			return rules.PlanRequest{}, true, nil
		}
		return rules.PlanRequest{}, false, err
	}
	if err != nil {
		return rules.PlanRequest{}, false, fmt.Errorf("%w: no match statement covers %s", ErrDenied, coll)
	}
	if err := readErr(); err != nil {
		return rules.PlanRequest{}, false, err
	}
	if limit > 0 { // an aggregation without a limit has none, as request.query.limit
		fctx["limit"] = limit
	}
	return rules.PlanRequest{
		Subject: a.withShapedToken(p).Ref(), Action: "list", ResourceType: typ, Context: fctx,
		Parents: []rules.Ref{{Type: "Collection", ID: top}},
		Unknown: a.unknownLookups(ctx, typ, fctx), Fitted: true,
	}, false, nil
}

// listOp is p's list of documents that aren't known yet, for the rules. The
// function it returns is the error of the first document that couldn't be read.
func (a *API) listOp(ctx context.Context, p Principal) (firestore.Op, func() error) {
	var failed error
	types := map[string]map[string]string{}
	return firestore.Op{
		UID: fsUID(p), Token: fsToken(p),
		Read: func(path string) (map[string]any, error) {
			dd, err := a.storedDoc(ctx, path)
			if err != nil && failed == nil {
				failed = err
			}
			types[path] = dd.Types
			return dd.New, err
		},
		ReadTypes: func(path string) map[string]string { return types[path] },
	}, func() error { return failed }
}

type checkedKey struct{}

// withEachChecked says that each document that a plan lets through is held
// against the rules once more.
func withEachChecked(ctx context.Context) context.Context {
	return context.WithValue(ctx, checkedKey{}, true)
}

// unknownLookups names what the rules look up at a path that depends on the
// document. A plan can't tell what is there, so where nothing looks at the
// documents again, such as for a count, no filter may come of it.
func (a *API) unknownLookups(ctx context.Context, typ string, fctx map[string]any) []string {
	if ctx.Value(checkedKey{}) != nil {
		return nil
	}
	return a.Firestore.UnknownLookups(typ, fctx)
}

// planCoveredSiblings plans a query on a collection that a workload may use
// where no match covers a document, while some documents of the collection
// are covered. Unmatched documents stay open; covered ones keep their rules.
func (a *API) planCoveredSiblings(ctx context.Context, pl Planner, p Principal, top, coll string, limit int) (rulesFilter, error) {
	paths := a.Firestore.CoveredDocuments(coll)
	var out rulesFilter
	var covered, allowed []query.Pred
	open := 0
	for _, path := range paths {
		id := query.Cmp(query.DocumentID, query.OpEq, path)
		covered = append(covered, id)
		op, readErr := a.listOp(ctx, p)
		typ, fctx, err := a.Firestore.ListDoc(path, op)
		if err != nil {
			continue
		}
		if err := readErr(); err != nil {
			return rulesFilter{}, err
		}
		if limit > 0 {
			fctx["limit"] = limit
		}
		rf, err := planned(ctx, pl, rules.PlanRequest{
			Subject: a.withShapedToken(p).Ref(), Action: "list", ResourceType: typ, Context: fctx,
			Parents: []rules.Ref{{Type: "Collection", ID: top}},
			Unknown: a.unknownLookups(ctx, typ, fctx), Fitted: true,
		}, coll)
		if err != nil {
			if errors.Is(err, ErrDenied) {
				continue
			}
			return rulesFilter{}, err
		}
		out.omitted = append(out.omitted, rf.omitted...)
		if rf.pred == nil {
			allowed = append(allowed, id)
			open++
			continue
		}
		allowed = append(allowed, query.And(id, rf.pred))
	}
	if open == len(paths) && len(out.omitted) == 0 {
		return rulesFilter{}, nil
	}
	unmatched := query.Not(query.Or(covered...))
	if len(allowed) == 0 {
		out.pred = unmatched
		return out, nil
	}
	out.pred = query.Or(append([]query.Pred{unmatched}, allowed...)...)
	return out, nil
}

// FirestoreCase is a request as an app made it to Firestore, with all that
// there was before it, so that imported rules can be asked about it without a
// database.
type FirestoreCase struct {
	UID       string // of who asks; a guest has none
	Claims    map[string]any
	Documents map[string]map[string]any // by path
	Get       string                    // the document that is read, if there are no writes
	Writes    []FirestoreWrite          // each to another document
}

// FirestoreWrite is one write of a FirestoreCase.
type FirestoreWrite struct {
	Op   string // create, set, update or delete
	Path string
	// Data has the fields by their whole names. An update keeps the fields
	// that aren't here, and a set doesn't.
	Data map[string]any
	// ServerTimestamps are whole names of fields that get the write's time.
	ServerTimestamps []string
}

// at is the write with its server timestamps in the data.
func (w FirestoreWrite) at(now time.Time) map[string]any {
	if len(w.ServerTimestamps) == 0 {
		return w.Data
	}
	data := maps.Clone(w.Data)
	for _, f := range w.ServerTimestamps {
		data[f] = now.UTC().Format(timestampLayout)
	}
	return data
}

// Check tells why the Data API can't be asked this, whatever the rules say.
func (c FirestoreCase) Check() error {
	paths := slices.Sorted(maps.Keys(c.Documents))
	if len(c.Writes) == 0 {
		paths = append(paths, c.Get)
	}
	for _, w := range c.Writes {
		paths = append(paths, w.Path)
	}
	for _, p := range paths {
		switch {
		case len(p) > maxDocPath:
			return fmt.Errorf("a document's path has at most %d bytes, and one here has %d", maxDocPath, len(p))
		// A slash at an end is a part that is empty.
		case checkDocPath(p) != nil, strings.Trim(p, "/") != p:
			return fmt.Errorf("%q isn't a document's path", p)
		}
	}
	for _, w := range c.Writes {
		switch _, there := c.Documents[w.Path]; {
		case w.Op == "create" && there:
			return fmt.Errorf("it creates %q, which is there", w.Path)
		case w.Op == "update" && !there:
			return fmt.Errorf("it updates %q, which isn't there", w.Path)
		}
	}
	return nil
}

// AskFirestoreRules tells whether the Data API with this imported ruleset
// would allow a case that passes Check, at the time now. Each write is decided
// on what was there before all of them and, for getAfter() and existsAfter(),
// on what all of them leave behind. One no is a no.
func AskFirestoreRules(ctx context.Context, rs *rules.RuleSet, m *firestore.Manifest, c FirestoreCase, now time.Time) bool {
	eng := rules.New(rs)
	eng.Loader = newCaseLoader(m, c.Documents)
	eng.Now = func() time.Time { return now }
	a := &API{Rules: eng, Firestore: m}
	p := Principal{AuthType: event.AuthUnauthenticated}
	if c.UID != "" {
		p = Principal{AuthType: event.AuthUser, ID: c.UID, UID: c.UID, Token: c.Claims}
	}
	// There is no log to read getAfter()'s documents from: they are the case's.
	ctx = context.WithValue(ctx, storedKey{}, c.Documents)
	// Whatever keeps the rules from deciding keeps the Data API from doing it too.
	allowed := func(action, path string, old, next, rctx map[string]any) bool {
		_, err := a.decideFirestore(ctx, p, action, path, old, next, rctx)
		return err == nil
	}
	if len(c.Writes) == 0 {
		return allowed("get", c.Get, c.Documents[c.Get], nil, nil)
	}
	type asked struct {
		action, path    string
		old, next, rctx map[string]any
	}
	asks, after := make([]asked, len(c.Writes)), make(map[string]map[string]any, len(c.Writes))
	for i, w := range c.Writes {
		w.Data = w.at(now)
		old, there := c.Documents[w.Path]
		action, next, rctx := w.Op, w.Data, map[string]any(nil)
		if action == "set" {
			if action = "create"; there {
				action = "update"
			}
		}
		if action == "update" {
			mask := changedFields(old, next)
			if w.Op == "update" {
				mask = slices.Sorted(maps.Keys(w.Data))
				next = maps.Clone(old)
				maps.Copy(next, w.Data)
			}
			fields := make([]any, len(mask))
			for i, f := range mask {
				fields[i] = f
			}
			rctx = map[string]any{"updateMask": fields}
		}
		if action == "delete" {
			next = nil
		}
		asks[i], after[w.Path] = asked{action, w.Path, old, next, rctx}, next
	}
	ctx = withAfter(ctx, after)
	for _, w := range asks {
		if !allowed(w.action, w.path, w.old, w.next, w.rctx) {
			return false
		}
	}
	return true
}

// caseLoader finds what get() and exists() look up among a case's documents,
// as projection.RulesLoader does in the database.
type caseLoader struct {
	collections map[string]string // by entity type
	documents   map[string]map[string]any
}

func newCaseLoader(m *firestore.Manifest, documents map[string]map[string]any) caseLoader {
	l := caseLoader{collections: map[string]string{}, documents: documents}
	for _, t := range m.Types {
		if t.Collection != "" {
			l.collections[t.Name] = t.Collection
		}
	}
	return l
}

// Load implements rules.Loader.
func (l caseLoader) Load(_ context.Context, uid cedar.EntityUID) (*rules.Loaded, error) {
	coll, ok := l.collections[string(uid.Type)]
	if !ok {
		return nil, nil
	}
	doc, ok := l.documents[coll+"/"+string(uid.ID)]
	if !ok {
		return nil, nil
	}
	return &rules.Loaded{Attrs: doc, Parents: []cedar.EntityUID{cedar.NewEntityUID("Collection", cedar.String(coll))}}, nil
}

// storedKey is for the documents that getAfter() and the counts read in place of the log's.
type storedKey struct{}

type typesKey struct{}

// typesOfDoc are the type maps of the stored and the proposed document.
type typesOfDoc struct{ old, next map[string]string }

// withDocTypes carries the type maps of the document that the rules are asked
// about, so that they can tell a time from its text, and a double from a whole
// number.
func withDocTypes(ctx context.Context, old, next map[string]string) context.Context {
	if len(old) == 0 && len(next) == 0 {
		return ctx
	}
	return context.WithValue(ctx, typesKey{}, typesOfDoc{old, next})
}

type writeTimeKey struct{}

// withWriteTime carries the time that a write's server timestamps get to
// imported rules, whose request.time it is.
func withWriteTime(ctx context.Context, at time.Time) context.Context {
	return context.WithValue(ctx, writeTimeKey{}, at)
}

func writeTimeFrom(ctx context.Context) *time.Time {
	if at, ok := ctx.Value(writeTimeKey{}).(time.Time); ok {
		return &at
	}
	return nil
}

type afterKey struct{}

// withAfter carries the finished state of a batch's documents, by path
// (nil: deleted), to the rules of each of its writes.
func withAfter(ctx context.Context, after map[string]map[string]any) context.Context {
	return context.WithValue(ctx, afterKey{}, after)
}

func afterFrom(ctx context.Context) map[string]map[string]any {
	m, _ := ctx.Value(afterKey{}).(map[string]map[string]any)
	return m
}

// storedDoc reads a document as the log has it now, with no New if there is none,
// for getAfter() of a document that the request doesn't write, and for the
// counts of one that get() finds.
func (a *API) storedDoc(ctx context.Context, path string) (event.DocumentData, error) {
	if err := checkDocPath(path); err != nil {
		return event.DocumentData{}, nil //nolint:nilerr // a path that can't be a document names none
	}
	l, err := a.log(path)
	if err != nil {
		return event.DocumentData{}, err
	}
	cur, _, exists, err := l.Current(ctx, path)
	if err != nil || !exists {
		return event.DocumentData{}, err
	}
	return cur.Document()
}
