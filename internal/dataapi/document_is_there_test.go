package dataapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

type thereEnv struct {
	t   *testing.T
	res *firestore.Result
	rs  *rules.RuleSet
	m   *firestore.Manifest
	src string
}

func newThereEnv(t *testing.T, lines ...string) *thereEnv {
	t.Helper()
	src := "rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n" +
		strings.Join(lines, "\n") + "\n  }\n}\n"
	res, err := firestore.Translate(src, firestore.DefaultOptions())
	if err != nil {
		t.Fatalf("translate failed: %v\n%s", err, src)
	}
	dir := t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		t.Fatal(err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatalf("imported rules did not load: %v\n%s\n%s", err, res.Schema, res.Policies)
	}
	m, err := firestore.LoadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	return &thereEnv{t: t, res: res, rs: rs, m: m, src: src}
}

func (e *thereEnv) whole() {
	e.t.Helper()
	if r := e.res.Report; len(r.Issues) > 0 || r.Translated != r.Allows {
		e.t.Fatalf("import translated %d of %d rules, want all:\n%s\n%s", r.Translated, r.Allows, r.Markdown(), e.src)
	}
}

func (e *thereEnv) ask(c FirestoreCase) bool {
	e.t.Helper()
	if err := c.Check(); err != nil {
		e.t.Fatalf("invalid case %+v: %v", c, err)
	}
	return AskFirestoreRules(e.t.Context(), e.rs, e.m, c, time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC))
}

func thereRand(prefix string) string {
	return prefix + strconv.Itoa(1000+rand.IntN(900000))
}

type thereHTTP struct {
	t   *testing.T
	api *API
	srv *httptest.Server
	eng *rules.Engine
	env *thereEnv
}

func newThereHTTP(t *testing.T, lines ...string) *thereHTTP {
	t.Helper()
	_, js := testenv.NATS(t)
	l := &commitlog.Log{JS: js, Scope: scope}
	if err := l.Ensure(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	env := newThereEnv(t, lines...)
	eng := rules.New(env.rs)
	api := &API{Log: l, Rules: eng, Firestore: env.m, Source: "//test/there", TrustPayloadHeader: true}
	srv := httptest.NewServer(api.Handler())
	t.Cleanup(srv.Close)
	return &thereHTTP{t: t, api: api, srv: srv, eng: eng, env: env}
}

func (h *thereHTTP) send(who *Claims, method, path string, body any) (int, string) {
	h.t.Helper()
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			h.t.Fatal(err)
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(h.t.Context(), method, h.srv.URL+path, rd)
	if err != nil {
		h.t.Fatal(err)
	}
	if who != nil {
		req.Header.Set(PayloadHeader, token(*who))
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	got, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(got)
}

type therePlanSpy struct {
	*rules.Engine
	last *rules.Plan
}

var errTherePlanned = fmt.Errorf("plan captured")

func (s therePlanSpy) Plan(ctx context.Context, r rules.PlanRequest) (rules.Plan, error) {
	p, err := s.Engine.Plan(ctx, r)
	if err != nil {
		return rules.Plan{}, err
	}
	*s.last = p
	return rules.Plan{}, errTherePlanned
}

func thereEvalFilter(t *testing.T, f rules.Filter, doc map[string]any) bool {
	t.Helper()
	switch {
	case f.Const != nil:
		return *f.Const
	case f.Not != nil:
		return !thereEvalFilter(t, *f.Not, doc)
	case len(f.And) > 0:
		for _, sub := range f.And {
			if !thereEvalFilter(t, sub, doc) {
				return false
			}
		}
		return true
	case len(f.Or) > 0:
		for _, sub := range f.Or {
			if thereEvalFilter(t, sub, doc) {
				return true
			}
		}
		return false
	case f.Op == "has":
		_, ok := doc[f.Field]
		return ok
	case f.Op == "==":
		v, ok := doc[f.Field]
		return ok && v == f.Value
	case f.Op == "!=":
		v, ok := doc[f.Field]
		return ok && v != f.Value
	default:
		t.Fatalf("unexpected filter node: %+v", f)
		return false
	}
}

func therePlanAllows(t *testing.T, p rules.Plan, doc map[string]any) bool {
	t.Helper()
	switch p.Outcome {
	case rules.PlanAllowAll:
		return true
	case rules.PlanDenyAll:
		return false
	case rules.PlanConditional:
		for _, r := range p.Forbids {
			if r.Filter != nil && thereEvalFilter(t, *r.Filter, doc) {
				return false
			}
		}
		for _, r := range p.Permits {
			if r.Filter != nil && thereEvalFilter(t, *r.Filter, doc) {
				return true
			}
		}
		return false
	default:
		t.Fatalf("unexpected plan outcome: %q", p.Outcome)
		return false
	}
}

// TestThereGetMissing checks resource == null and resource != null on get for
// missing and existing documents across both sides, negation, functions,
// boolean operators in both orders, and ternary conditions.
func TestThereGetMissing(t *testing.T) {
	alice := thereRand("alice")
	bob := thereRand("bob")
	admin := thereRand("admin")
	env := newThereEnv(t,
		"function isFree() { return resource == null; }",
		"function isTaken() { return resource != null; }",
		"function isNull(r) { return r == null; }",
		"function isNotNull(r) { return r != null; }",
		"function viaLet() { let r = resource; return r == null; }",
		"match /eq/{id} { allow get: if resource == null; }",
		"match /eqr/{id} { allow get: if null == resource; }",
		"match /ne/{id} { allow get: if resource != null; }",
		"match /ner/{id} { allow get: if null != resource; }",
		"match /noteq/{id} { allow get: if !(resource == null); }",
		"match /notne/{id} { allow get: if !(resource != null); }",
		"match /notnot/{id} { allow get: if !!(resource == null); }",
		"match /notr/{id} { allow get: if !(null == resource); }",
		"match /notnr/{id} { allow get: if !(null != resource); }",
		"match /fneq/{id} { allow get: if isFree(); }",
		"match /fnne/{id} { allow get: if isTaken(); }",
		"match /fnarg/{id} { allow get: if isNull(resource); }",
		"match /fnargne/{id} { allow get: if isNotNull(resource); }",
		"match /fnlet/{id} { allow get: if viaLet(); }",
		"match /or1/{id} { allow get: if resource == null || resource.data.owner == request.auth.uid; }",
		"match /or2/{id} { allow get: if resource.data.owner == request.auth.uid || resource == null; }",
		"match /and1/{id} { allow get: if resource != null && resource.data.owner == request.auth.uid; }",
		"match /and2/{id} { allow get: if resource.data.owner == request.auth.uid && resource != null; }",
		"match /andauth1/{id} { allow get: if resource == null && request.auth != null; }",
		"match /andauth2/{id} { allow get: if request.auth != null && resource == null; }",
		fmt.Sprintf("match /oradmin1/{id} { allow get: if resource != null || request.auth.uid == '%s'; }", admin),
		fmt.Sprintf("match /oradmin2/{id} { allow get: if request.auth.uid == '%s' || resource != null; }", admin),
		"match /tern1/{id} { allow get: if resource == null ? true : resource.data.owner == request.auth.uid; }",
		"match /tern2/{id} { allow get: if resource != null ? resource.data.owner == request.auth.uid : true; }",
		"match /tern3/{id} { allow get: if resource == null ? request.auth != null : false; }",
		"match /tern4/{id} { allow get: if resource != null ? false : request.auth != null; }",
		"match /ternnot/{id} { allow get: if !(resource == null ? false : true); }",
		"match /ternval1/{id} { allow get: if (resource != null ? resource.data.owner : null) == null; }",
		"match /ternval2/{id} { allow get: if request.auth != null && (resource == null ? null : resource.data.owner) == request.auth.uid; }",
		"match /readfree/{id} { allow read: if resource == null || resource.data.owner == request.auth.uid; }",
	)
	env.whole()

	type check struct {
		coll string
		// missGuest, missAlice, missAdmin: when document does not exist
		missGuest, missAlice, missAdmin bool
		// hereGuest, hereAlice, hereBob: when document exists with owner=alice
		hereGuest, hereAlice, hereBob bool
	}
	checks := []check{
		{"eq", true, true, true, false, false, false},
		{"eqr", true, true, true, false, false, false},
		{"ne", false, false, false, true, true, true},
		{"ner", false, false, false, true, true, true},
		{"noteq", false, false, false, true, true, true},
		{"notne", true, true, true, false, false, false},
		{"notnot", true, true, true, false, false, false},
		{"notr", false, false, false, true, true, true},
		{"notnr", true, true, true, false, false, false},
		{"fneq", true, true, true, false, false, false},
		{"fnne", false, false, false, true, true, true},
		{"fnarg", true, true, true, false, false, false},
		{"fnargne", false, false, false, true, true, true},
		{"fnlet", true, true, true, false, false, false},
		{"or1", true, true, true, false, true, false},
		{"or2", true, true, true, false, true, false},
		{"and1", false, false, false, false, true, false},
		{"and2", false, false, false, false, true, false},
		{"andauth1", false, true, true, false, false, false},
		{"andauth2", false, true, true, false, false, false},
		{"oradmin1", false, false, true, true, true, true},
		{"oradmin2", false, false, true, true, true, true},
		{"tern1", true, true, true, false, true, false},
		{"tern2", true, true, true, false, true, false},
		{"tern3", false, true, true, false, false, false},
		{"tern4", false, true, true, false, false, false},
		{"ternnot", true, true, true, false, false, false},
		{"ternval1", true, true, true, false, false, false},
		{"ternval2", false, false, false, false, true, false},
		{"readfree", true, true, true, false, true, false},
	}

	for _, c := range checks {
		id := thereRand("d")
		path := c.coll + "/" + id
		empty := map[string]map[string]any{}
		present := map[string]map[string]any{path: {"owner": alice}}

		for _, tc := range []struct {
			label string
			uid   string
			docs  map[string]map[string]any
			want  bool
		}{
			{"missing/guest", "", empty, c.missGuest},
			{"missing/alice", alice, empty, c.missAlice},
			{"missing/admin", admin, empty, c.missAdmin},
			{"present/guest", "", present, c.hereGuest},
			{"present/owner", alice, present, c.hereAlice},
			{"present/other", bob, present, c.hereBob},
		} {
			got := env.ask(FirestoreCase{UID: tc.uid, Documents: tc.docs, Get: path})
			if got != tc.want {
				t.Errorf("%s (%s): got %v, want %v", c.coll, tc.label, got, tc.want)
			}
		}
	}
}

// TestThereLookIntoMissing checks that anything looking into resource is an
// error on both missing get and create (including inside !), never allowing by
// itself, while still working on existing documents and letting a true ||
// sibling allow.
func TestThereLookIntoMissing(t *testing.T) {
	alice := thereRand("alice")
	bob := thereRand("bob")
	admin := thereRand("admin")
	defVal := thereRand("def")
	otherVal := thereRand("oth")

	env := newThereEnv(t,
		"match /datanull/{id} { allow get, create: if resource.data == null; }",
		"match /nulldata/{id} { allow get, create: if null == resource.data; }",
		"match /datanonnull/{id} { allow get, create: if resource.data != null; }",
		"match /nonnulldata/{id} { allow get, create: if null != resource.data; }",
		"match /notdatanull/{id} { allow get, create: if !(resource.data == null); }",
		"match /notdatanonnull/{id} { allow get, create: if !(resource.data != null); }",
		fmt.Sprintf("match /getdef/{id} { allow get, create: if resource.data.get('x', '%s') == '%s'; }", defVal, defVal),
		fmt.Sprintf("match /getne/{id} { allow get, create: if resource.data.get('x', '%s') != '%s'; }", defVal, otherVal),
		fmt.Sprintf("match /notget/{id} { allow get, create: if !(resource.data.get('x', '%s') == '%s'); }", defVal, otherVal),
		"match /ideq/{id} { allow get, create: if resource.id == id; }",
		fmt.Sprintf("match /idne/{id} { allow get, create: if resource.id != '%s'; }", otherVal),
		fmt.Sprintf("match /notid/{id} { allow get, create: if !(resource.id == '%s'); }", otherVal),
		"match /fldeq/{id} { allow get, create: if resource.data.owner == request.auth.uid; }",
		fmt.Sprintf("match /fldne/{id} { allow get, create: if resource.data.owner != '%s'; }", otherVal),
		fmt.Sprintf("match /notfld/{id} { allow get, create: if !(resource.data.owner == '%s'); }", otherVal),
		"match /fldnull/{id} { allow get, create: if resource.data.owner == null; }",
		"match /notfldnull/{id} { allow get, create: if !(resource.data.owner == null); }",
		"match /boolflag/{id} { allow get, create: if resource.data.flag; }",
		"match /notbool/{id} { allow get, create: if !resource.data.flag; }",
		"match /keysonly/{id} { allow get, create: if resource.data.keys().hasOnly(['owner', 'flag']); }",
		"match /notkeysany/{id} { allow get, create: if !resource.data.keys().hasAny(['banned']); }",
		"match /sizezero/{id} { allow get, create: if resource.data.size() == 0; }",
		"match /notsize/{id} { allow get, create: if !(resource.data.size() > 0); }",
		fmt.Sprintf("match /or1/{id} { allow get, create: if resource.data == null || request.auth.uid == '%s'; }", admin),
		fmt.Sprintf("match /or2/{id} { allow get, create: if resource.id == id || request.auth.uid == '%s'; }", admin),
		fmt.Sprintf("match /or3/{id} { allow get, create: if resource.data.get('x', '%s') == '%s' || request.auth.uid == '%s'; }", defVal, defVal, admin),
	)
	env.whole()

	// Every one of these must be false on missing get AND on create, while
	// existing documents still behave as Firestore does.
	for _, tc := range []struct {
		coll     string
		present  map[string]any
		wantHere bool
	}{
		{"datanull", map[string]any{"owner": alice}, false},
		{"nulldata", map[string]any{"owner": alice}, false},
		{"datanonnull", map[string]any{"owner": alice}, true},
		{"nonnulldata", map[string]any{"owner": alice}, true},
		{"notdatanull", map[string]any{"owner": alice}, true},
		{"notdatanonnull", map[string]any{"owner": alice}, false},
		{"getdef", map[string]any{"owner": alice}, true},
		{"getne", map[string]any{"owner": alice}, true},
		{"notget", map[string]any{"owner": alice}, true},
		{"ideq", map[string]any{"owner": alice}, true},
		{"idne", map[string]any{"owner": alice}, true},
		{"notid", map[string]any{"owner": alice}, true},
		{"fldeq", map[string]any{"owner": alice}, true},
		{"fldne", map[string]any{"owner": alice}, true},
		{"notfld", map[string]any{"owner": alice}, true},
		{"fldnull", map[string]any{"owner": nil}, true},
		{"notfldnull", map[string]any{"owner": alice}, true},
		{"boolflag", map[string]any{"flag": true}, true},
		{"notbool", map[string]any{"flag": false}, true},
		{"keysonly", map[string]any{"owner": alice, "flag": true}, true},
		{"notkeysany", map[string]any{"owner": alice}, true},
		{"sizezero", map[string]any{}, true},
		{"notsize", map[string]any{}, true},
	} {
		id := thereRand("p")
		path := tc.coll + "/" + id
		empty := map[string]map[string]any{}

		if got := env.ask(FirestoreCase{UID: alice, Documents: empty, Get: path}); got {
			t.Errorf("%s: missing get allowed, want false", tc.coll)
		}
		if got := env.ask(FirestoreCase{UID: "", Documents: empty, Get: path}); got {
			t.Errorf("%s: missing guest get allowed, want false", tc.coll)
		}
		if got := env.ask(FirestoreCase{
			UID:       alice,
			Documents: empty,
			Writes:    []FirestoreWrite{{Op: "create", Path: path, Data: map[string]any{"owner": alice}}},
		}); got {
			t.Errorf("%s: create allowed, want false", tc.coll)
		}
		if got := env.ask(FirestoreCase{
			UID:       alice,
			Documents: map[string]map[string]any{path: tc.present},
			Get:       path,
		}); got != tc.wantHere {
			t.Errorf("%s: existing get got %v, want %v", tc.coll, got, tc.wantHere)
		}
	}

	// An error looking into resource in the left side of || must still allow
	// when the right side is true, and deny when the right side is false.
	for _, coll := range []string{"or1", "or2", "or3"} {
		id := thereRand("q")
		path := coll + "/" + id
		empty := map[string]map[string]any{}
		if !env.ask(FirestoreCase{UID: admin, Documents: empty, Get: path}) {
			t.Errorf("%s: missing get for admin denied, want true", coll)
		}
		if env.ask(FirestoreCase{UID: bob, Documents: empty, Get: path}) {
			t.Errorf("%s: missing get for bob allowed, want false", coll)
		}
		if !env.ask(FirestoreCase{
			UID:       admin,
			Documents: empty,
			Writes:    []FirestoreWrite{{Op: "create", Path: path, Data: map[string]any{"n": 1}}},
		}) {
			t.Errorf("%s: create for admin denied, want true", coll)
		}
		if env.ask(FirestoreCase{
			UID:       bob,
			Documents: empty,
			Writes:    []FirestoreWrite{{Op: "create", Path: path, Data: map[string]any{"n": 1}}},
		}) {
			t.Errorf("%s: create for bob allowed, want false", coll)
		}
	}
}

// TestThereCreateMissing checks create through the Data API HTTP handler:
// resource == null is true, resource != null is false, looking into resource is
// refused, and request.resource.data / request.resource.id continue to work.
func TestThereCreateMissing(t *testing.T) {
	alice := thereRand("alice")
	bob := thereRand("bob")
	defVal := thereRand("def")

	h := newThereHTTP(t,
		"function isNew() { return resource == null; }",
		"match /ok/{id} { allow create: if resource == null && request.resource.data.owner == request.auth.uid; }",
		"match /okfn/{id} { allow create: if isNew() && request.resource.id == id; }",
		"match /oktern/{id} { allow create: if resource == null ? request.resource.data.get('k', '"+defVal+"') == '"+defVal+"' : false; }",
		"match /okor/{id} { allow create: if resource.data.owner == request.auth.uid || null == resource; }",
		"match /none/{id} { allow create: if resource != null; }",
		"match /noteq/{id} { allow create: if !(resource == null); }",
		"match /baddata/{id} { allow create: if resource.data == null; }",
		"match /badget/{id} { allow create: if resource.data.get('x', 'a') == 'a'; }",
		"match /badid/{id} { allow create: if resource.id == id; }",
		"match /badnot/{id} { allow create: if !(resource.data == null); }",
		"match /badidnot/{id} { allow create: if !(resource.id == 'other'); }",
	)
	h.env.whole()

	aliceClaims := &Claims{Sub: alice}
	bobClaims := &Claims{Sub: bob}

	for _, tc := range []struct {
		coll string
		who  *Claims
		body map[string]any
		want int
	}{
		{"ok", aliceClaims, map[string]any{"owner": alice}, http.StatusCreated},
		{"ok", bobClaims, map[string]any{"owner": alice}, http.StatusForbidden},
		{"okfn", aliceClaims, map[string]any{"owner": alice}, http.StatusCreated},
		{"oktern", aliceClaims, map[string]any{"owner": alice}, http.StatusCreated},
		{"okor", aliceClaims, map[string]any{"owner": alice}, http.StatusCreated},
		{"none", aliceClaims, map[string]any{"owner": alice}, http.StatusForbidden},
		{"noteq", aliceClaims, map[string]any{"owner": alice}, http.StatusForbidden},
		{"baddata", aliceClaims, map[string]any{"owner": alice}, http.StatusForbidden},
		{"badget", aliceClaims, map[string]any{"owner": alice}, http.StatusForbidden},
		{"badid", aliceClaims, map[string]any{"owner": alice}, http.StatusForbidden},
		{"badnot", aliceClaims, map[string]any{"owner": alice}, http.StatusForbidden},
		{"badidnot", aliceClaims, map[string]any{"owner": alice}, http.StatusForbidden},
	} {
		id := thereRand("c")
		status, said := h.send(tc.who, http.MethodPost, "/v1/documents/"+tc.coll+"/"+id, tc.body)
		if status != tc.want {
			t.Errorf("POST %s/%s: got %d (%s), want %d", tc.coll, id, status, said, tc.want)
		}
	}
}

// TestThereUnchanged checks that existing documents, list, update, delete, and
// the Data API's 404 for missing documents behave as they already do.
func TestThereUnchanged(t *testing.T) {
	alice := thereRand("alice")
	bob := thereRand("bob")

	h := newThereHTTP(t,
		"match /docs/{id} {",
		"  allow get: if resource != null && resource.data.owner == request.auth.uid && resource.id == id && resource.data.get('tag', 'ok') == 'ok';",
		"  allow list: if resource.data.owner == request.auth.uid;",
		"  allow create: if resource == null && request.resource.data.owner == request.auth.uid;",
		"  allow update: if resource != null && resource.data.owner == request.auth.uid && resource.id == id && request.resource.data.diff(resource.data).affectedKeys().hasOnly(['title']);",
		"  allow delete: if resource != null && resource.data.owner == request.auth.uid && resource.data.get('locked', false) == false;",
		"}",
		"match /readfree/{id} {",
		"  allow read: if resource == null || resource.data.owner == request.auth.uid;",
		"}",
		"match /listpresent/{id} { allow list: if resource != null; }",
		"match /listmissing/{id} { allow list: if resource == null; }",
		"match /missingallow/{id} { allow get: if resource == null; }",
		"match /missingdeny/{id} { allow get: if false; }",
		"match /updnull/{id} { allow update: if resource == null; }",
		"match /delnull/{id} { allow delete: if resource == null; }",
	)
	h.env.whole()

	aliceClaims := &Claims{Sub: alice}
	bobClaims := &Claims{Sub: bob}

	// Create, update, and delete on an existing document via HTTP.
	id := thereRand("u")
	docPath := "docs/" + id
	if st, s := h.send(aliceClaims, http.MethodPost, "/v1/documents/"+docPath, map[string]any{"owner": alice, "title": "v1"}); st != http.StatusCreated {
		t.Fatalf("create %s: %d %s", docPath, st, s)
	}
	if st, s := h.send(aliceClaims, http.MethodPatch, "/v1/documents/"+docPath+"?updateMask=title", map[string]any{"title": "v2"}); st != http.StatusOK {
		t.Errorf("owner update %s: got %d (%s), want 200", docPath, st, s)
	}
	if st, s := h.send(bobClaims, http.MethodPatch, "/v1/documents/"+docPath+"?updateMask=title", map[string]any{"title": "v3"}); st != http.StatusForbidden {
		t.Errorf("stranger update %s: got %d (%s), want 403", docPath, st, s)
	}
	if st, s := h.send(bobClaims, http.MethodDelete, "/v1/documents/"+docPath, nil); st != http.StatusForbidden {
		t.Errorf("stranger delete %s: got %d (%s), want 403", docPath, st, s)
	}
	if st, s := h.send(aliceClaims, http.MethodDelete, "/v1/documents/"+docPath, nil); st != http.StatusOK {
		t.Errorf("owner delete %s: got %d (%s), want 200", docPath, st, s)
	}

	// Existing-document get, update, delete via AskFirestoreRules.
	doc2 := "docs/" + thereRand("e")
	docs := map[string]map[string]any{doc2: {"owner": alice, "title": "v1"}}
	if !h.env.ask(FirestoreCase{UID: alice, Documents: docs, Get: doc2}) {
		t.Errorf("existing get for owner denied, want true")
	}
	if h.env.ask(FirestoreCase{UID: bob, Documents: docs, Get: doc2}) {
		t.Errorf("existing get for stranger allowed, want false")
	}
	updPath := "updnull/" + thereRand("un")
	if h.env.ask(FirestoreCase{UID: alice, Documents: map[string]map[string]any{updPath: {"a": 1}}, Writes: []FirestoreWrite{{Op: "update", Path: updPath, Data: map[string]any{"a": 2}}}}) {
		t.Errorf("update with resource == null allowed, want false")
	}
	delPath := "delnull/" + thereRand("dn")
	if h.env.ask(FirestoreCase{UID: alice, Documents: map[string]map[string]any{delPath: {"a": 1}}, Writes: []FirestoreWrite{{Op: "delete", Path: delPath}}}) {
		t.Errorf("delete with resource == null allowed, want false")
	}

	// Missing documents still answer 404 on update/delete before asking rules.
	for _, coll := range []string{"missingallow", "missingdeny", "readfree"} {
		miss := "/v1/documents/" + coll + "/" + thereRand("m")
		if st, s := h.send(aliceClaims, http.MethodPatch, miss+"?updateMask=title", map[string]any{"title": "x"}); st != http.StatusNotFound {
			t.Errorf("PATCH %s: got %d (%s), want 404", miss, st, s)
		}
		if st, s := h.send(aliceClaims, http.MethodDelete, miss, nil); st != http.StatusNotFound {
			t.Errorf("DELETE %s: got %d (%s), want 404", miss, st, s)
		}
	}

	// List queries stay unchanged: filters match stored documents (which have no
	// synthetic __keys__ field) and resource == null does not widen list.
	var last rules.Plan
	h.api.Rules = therePlanSpy{Engine: h.eng, last: &last}
	ownDoc := map[string]any{"owner": alice}
	otherDoc := map[string]any{"owner": bob}

	for _, coll := range []string{"docs", "readfree"} {
		last = rules.Plan{}
		_, _ = h.send(aliceClaims, http.MethodPost, "/v1/query", map[string]any{"collection": coll, "limit": 5})
		if last.Outcome != rules.PlanConditional {
			t.Errorf("list %s: outcome = %q, want conditional", coll, last.Outcome)
			continue
		}
		if !therePlanAllows(t, last, ownDoc) {
			t.Errorf("list %s: filter rejected owner's document %+v (plan: %+v)", coll, ownDoc, last.Permits)
		}
		if therePlanAllows(t, last, otherDoc) {
			t.Errorf("list %s: filter allowed other user's document %+v (plan: %+v)", coll, otherDoc, last.Permits)
		}
	}

	last = rules.Plan{}
	_, _ = h.send(aliceClaims, http.MethodPost, "/v1/query", map[string]any{"collection": "listpresent", "limit": 5})
	if last.Outcome != rules.PlanAllowAll {
		t.Errorf("list listpresent (resource != null): outcome = %q, want allow_all", last.Outcome)
	}

	last = rules.Plan{}
	_, _ = h.send(aliceClaims, http.MethodPost, "/v1/query", map[string]any{"collection": "listmissing", "limit": 5})
	if last.Outcome != rules.PlanDenyAll {
		t.Errorf("list listmissing (resource == null): outcome = %q, want deny_all", last.Outcome)
	}
}
