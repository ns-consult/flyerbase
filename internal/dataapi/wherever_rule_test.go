package dataapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

type whereverRuleDocs struct {
	t      *testing.T
	api    *API
	srv    *httptest.Server
	eng    *rules.Engine
	rs     *rules.RuleSet
	m      *firestore.Manifest
	plans  *whereverRulePlans
	client *http.Client
}

type whereverRulePlans struct {
	*rules.Engine
	last *rules.Plan
}

var errWhereverRulePlanned = fmt.Errorf("%w: plan captured", ErrDenied)

func (p *whereverRulePlans) Plan(ctx context.Context, r rules.PlanRequest) (rules.Plan, error) {
	got, err := p.Engine.Plan(ctx, r)
	if err != nil {
		return got, err
	}
	*p.last = got
	return got, errWhereverRulePlanned
}

func newWhereverRuleDocs(t *testing.T, lines ...string) *whereverRuleDocs {
	t.Helper()
	_, js := testenv.NATS(t)
	l := &commitlog.Log{JS: js, Scope: scope}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if err := l.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	src := "rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n" +
		strings.Join(lines, "\n") + "\n  }\n}\n"
	res, err := firestore.Translate(src, firestore.DefaultOptions())
	if err != nil {
		t.Fatalf("Translate: %v\n%s", err, src)
	}
	if r := res.Report; len(r.Issues) > 0 || r.Translated != r.Allows {
		t.Fatalf("expected all allows translated, got %d/%d:\n%s", r.Translated, r.Allows, r.Markdown())
	}
	dir := t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		t.Fatal(err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatalf("LoadDir: %v\n%s\n%s", err, res.Schema, res.Policies)
	}
	m, err := firestore.LoadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	eng := rules.New(rs)
	pl := &whereverRulePlans{Engine: eng, last: new(rules.Plan)}
	api := &API{Log: l, Rules: pl, Firestore: m, Source: "//test/wherever-rule", TrustPayloadHeader: true}
	srv := httptest.NewServer(api.Handler())
	t.Cleanup(srv.Close)
	return &whereverRuleDocs{
		t: t, api: api, srv: srv, eng: eng, rs: rs, m: m, plans: pl,
		client: &http.Client{Timeout: 15 * time.Second},
	}
}

func whereverDocURL(name string) string {
	segs := strings.Split(name, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return "/v1/documents/" + strings.Join(segs, "/")
}

func (d *whereverRuleDocs) send(who *Claims, method, path string, body any) (int, string) {
	d.t.Helper()
	var r io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			d.t.Fatal(err)
		}
		r = bytes.NewReader(raw)
	}
	ctx, cancel := context.WithTimeout(d.t.Context(), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, d.srv.URL+path, r)
	if err != nil {
		d.t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if who != nil {
		req.Header.Set(PayloadHeader, token(*who))
	}
	resp, err := d.client.Do(req)
	if err != nil {
		d.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	said, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, strings.TrimSpace(string(said))
}

func (d *whereverRuleDocs) askGet(uid, path string, doc map[string]any) bool {
	d.t.Helper()
	ctx, cancel := context.WithTimeout(d.t.Context(), 15*time.Second)
	defer cancel()
	return AskFirestoreRules(ctx, d.rs, d.m, FirestoreCase{
		UID:       uid,
		Documents: map[string]map[string]any{path: doc},
		Get:       path,
	}, time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC))
}

func TestWhereverRuleDemo(t *testing.T) {
	d := newWhereverRuleDocs(t, `match /{path=**}/items/{item} { allow read, write: if request.auth != null; }`)
	alice := &Claims{Sub: "alice"}
	say := func(format string, args ...any) {
		if testing.Verbose() {
			fmt.Printf(format+"\n", args...)
		}
	}
	say("rule: match /{path=**}/items/{item} { allow read, write: if request.auth != null; }")

	writeChecks := []struct {
		label, path string
		wantAllow   bool
	}{
		{"top-level create", "items/a", true},
		{"2-level create", "partners/gold/items/acme", true},
		{"3-level create", "orgs/o1/partners/gold/items/acme", true},
		{"other collection", "partners/gold/other/acme", false},
		{"nested under item", "partners/gold/items/acme/notes/n1", false},
	}
	type demoResult struct {
		label     string
		got, want bool
		detail    string
	}
	var results []demoResult
	for _, tc := range writeChecks {
		st, body := d.send(alice, http.MethodPost, whereverDocURL(tc.path), map[string]any{"v": 1})
		got := st == http.StatusCreated
		verdict := "refused"
		if got {
			verdict = "allowed"
		}
		say("  %-18s %-38s -> %s (%d)", tc.label, tc.path, verdict, st)
		results = append(results, demoResult{tc.label + " " + tc.path, got, tc.wantAllow, fmt.Sprintf("%d %s", st, body)})
	}

	// Single-collection list at depth 2.
	*d.plans.last = rules.Plan{}
	listStatus, listBody := d.send(alice, http.MethodPost, "/v1/query", map[string]any{"collection": "partners/gold/items", "limit": 5})
	listGot := d.plans.last.Outcome == rules.PlanAllowAll
	say("  %-18s %-38s -> %s", "2-level list", "partners/gold/items", map[bool]string{true: "allowed", false: "refused"}[listGot])
	results = append(results, demoResult{"list partners/gold/items", listGot, true, fmt.Sprintf("%d %s", listStatus, listBody)})

	// Collection group query over items stays refused as today.
	*d.plans.last = rules.Plan{}
	grpStatus, grpBody := d.send(alice, http.MethodPost, "/v1/query", map[string]any{"collectionGroup": "items", "limit": 5})
	grpRefused := grpStatus == http.StatusForbidden && d.plans.last.Outcome == ""
	say("  %-18s %-38s -> %s (%d)", "collection group", "items", map[bool]string{true: "refused as today", false: "unexpected"}[grpRefused], grpStatus)
	results = append(results, demoResult{"collectionGroup items", grpRefused, true, fmt.Sprintf("%d %s", grpStatus, grpBody)})

	for _, r := range results {
		if r.got != r.want {
			t.Errorf("%s: got %v, want %v (%s)", r.label, r.got, r.want, r.detail)
		}
	}
}

func TestWhereverRuleDataAPIWritesAndReads(t *testing.T) {
	d := newWhereverRuleDocs(t,
		`match /{path=**}/items/{item} {`,
		`  allow get: if resource.data.open == true || path == 'orgs/o1/partners/gold';`,
		`  allow create: if request.auth != null && request.resource.data.owner == request.auth.uid;`,
		`  allow update: if request.auth != null && resource.data.owner == request.auth.uid;`,
		`  allow delete: if request.auth != null && request.auth.uid == 'admin';`,
		`}`,
		`match /partners/{p}/items/{item} {`,
		`  allow get: if p == 'gold' && resource.data.partnerOnly == true;`,
		`  allow create: if request.auth != null && p == 'gold' && item == 'via-partner';`,
		`}`,
	)
	alice := &Claims{Sub: "alice"}
	bob := &Claims{Sub: "bob"}
	admin := &Claims{Sub: "admin"}

	for _, path := range []string{"items/a", "partners/gold/items/acme", "orgs/o1/partners/gold/items/acme"} {
		// Create allowed for owner, refused for guest and mismatched owner.
		if st, body := d.send(nil, http.MethodPost, whereverDocURL(path), map[string]any{"owner": "alice"}); st != http.StatusForbidden {
			t.Errorf("guest create %s: %d %s, want 403", path, st, body)
		}
		if st, body := d.send(bob, http.MethodPost, whereverDocURL(path), map[string]any{"owner": "alice"}); st != http.StatusForbidden {
			t.Errorf("wrong-owner create %s: %d %s, want 403", path, st, body)
		}
		if st, body := d.send(alice, http.MethodPost, whereverDocURL(path), map[string]any{"owner": "alice", "v": 1}); st != http.StatusCreated {
			t.Fatalf("owner create %s: %d %s, want 201", path, st, body)
		}
		// Update allowed for owner, refused for bob.
		if st, body := d.send(bob, http.MethodPatch, whereverDocURL(path)+"?updateMask=v", map[string]any{"v": 2}); st != http.StatusForbidden {
			t.Errorf("non-owner update %s: %d %s, want 403", path, st, body)
		}
		if st, body := d.send(alice, http.MethodPatch, whereverDocURL(path)+"?updateMask=v", map[string]any{"v": 2}); st != http.StatusOK {
			t.Errorf("owner update %s: %d %s, want 200", path, st, body)
		}
		// Delete refused for alice, allowed for admin.
		if st, body := d.send(alice, http.MethodDelete, whereverDocURL(path), nil); st != http.StatusForbidden {
			t.Errorf("non-admin delete %s: %d %s, want 403", path, st, body)
		}
		if st, body := d.send(admin, http.MethodDelete, whereverDocURL(path), nil); st != http.StatusOK {
			t.Errorf("admin delete %s: %d %s, want 200", path, st, body)
		}
	}

	// Second match allows create without matching owner on partners/gold/items/via-partner.
	if st, body := d.send(bob, http.MethodPost, whereverDocURL("partners/gold/items/via-partner"), map[string]any{"owner": "someone"}); st != http.StatusCreated {
		t.Errorf("second-match create partners/gold/items/via-partner: %d %s, want 201", st, body)
	}
	if st, body := d.send(bob, http.MethodPost, whereverDocURL("partners/silver/items/via-partner"), map[string]any{"owner": "someone"}); st != http.StatusForbidden {
		t.Errorf("silver create partners/silver/items/via-partner: %d %s, want 403", st, body)
	}

	// Other collections and collections inside items remain refused (403).
	for _, blocked := range []string{"other/a", "partners/gold/other/acme", "items/a/notes/n1", "partners/gold/items/acme/notes/n1"} {
		if st, body := d.send(alice, http.MethodPost, whereverDocURL(blocked), map[string]any{"owner": "alice"}); st != http.StatusForbidden {
			t.Errorf("blocked create %s: %d %s, want 403", blocked, st, body)
		}
	}

	// Reads via AskFirestoreRules check both matches and path binding.
	if !d.askGet("", "partners/gold/items/acme", map[string]any{"open": true}) {
		t.Errorf("get partners/gold/items/acme (open=true): denied, want allowed")
	}
	if !d.askGet("", "partners/gold/items/acme", map[string]any{"open": false, "partnerOnly": true}) {
		t.Errorf("get partners/gold/items/acme (partnerOnly=true): denied, want allowed")
	}
	if d.askGet("", "partners/gold/items/acme", map[string]any{"open": false, "partnerOnly": false}) {
		t.Errorf("get partners/gold/items/acme (both false): allowed, want denied")
	}
	if !d.askGet("", "orgs/o1/partners/gold/items/acme", map[string]any{"open": false}) {
		t.Errorf("get orgs/o1/partners/gold/items/acme (path match): denied, want allowed")
	}
	if d.askGet("", "orgs/o2/partners/gold/items/acme", map[string]any{"open": false}) {
		t.Errorf("get orgs/o2/partners/gold/items/acme (path mismatch): allowed, want denied")
	}
	if d.askGet("", "partners/gold/items/acme/notes/n1", map[string]any{"open": true}) {
		t.Errorf("get partners/gold/items/acme/notes/n1: allowed, want denied")
	}
}

func TestWhereverRuleDataAPIListAndGroupRefused(t *testing.T) {
	d := newWhereverRuleDocs(t,
		`match /{path=**}/items/{item} {`,
		`  allow list: if resource.data.open == true;`,
		`}`,
		`match /partners/{p}/items/{item} {`,
		`  allow list: if request.auth != null && request.auth.uid == p;`,
		`}`,
	)
	gold := &Claims{Sub: "gold"}
	bob := &Claims{Sub: "bob"}

	listCases := []struct {
		name string
		who  *Claims
		coll string
		want rules.PlanOutcome
	}{
		{"top level guest", nil, "items", rules.PlanConditional},
		{"two levels partner match", gold, "partners/gold/items", rules.PlanAllowAll},
		{"two levels leading match", bob, "partners/gold/items", rules.PlanConditional},
		{"three levels leading match", bob, "orgs/o1/partners/gold/items", rules.PlanConditional},
		{"nested items inside items", nil, "items/a/items", rules.PlanConditional},
	}
	for _, tc := range listCases {
		t.Run(tc.name, func(t *testing.T) {
			*d.plans.last = rules.Plan{}
			st, body := d.send(tc.who, http.MethodPost, "/v1/query", map[string]any{"collection": tc.coll, "limit": 5})
			if got := d.plans.last.Outcome; got != tc.want {
				t.Errorf("query %s: outcome=%q, want %q (HTTP %d %s)", tc.coll, got, tc.want, st, body)
			}
		})
	}

	// Unmatched collections and collections inside items are refused before planning.
	for _, coll := range []string{"other", "partners/gold/other", "items/a/notes", "partners/gold/items/acme/notes"} {
		*d.plans.last = rules.Plan{}
		st, body := d.send(gold, http.MethodPost, "/v1/query", map[string]any{"collection": coll, "limit": 5})
		if st != http.StatusForbidden || d.plans.last.Outcome != "" {
			t.Errorf("query %s: HTTP %d outcome=%q body=%s, want 403 without plan", coll, st, d.plans.last.Outcome, body)
		}
	}

	// A collection group query over all items collections must stay refused as today.
	*d.plans.last = rules.Plan{}
	st, body := d.send(gold, http.MethodPost, "/v1/query", map[string]any{"collectionGroup": "items", "limit": 5})
	if st != http.StatusForbidden || d.plans.last.Outcome != "" {
		t.Errorf("collectionGroup query items: HTTP %d outcome=%q body=%s, want 403 refused as today", st, d.plans.last.Outcome, body)
	}
	*d.plans.last = rules.Plan{}
	st, body = d.send(gold, http.MethodPost, "/v1/aggregate", map[string]any{
		"collectionGroup": "items",
		"aggregations":    []map[string]any{{"alias": "n", "op": "count"}},
	})
	if st != http.StatusForbidden || d.plans.last.Outcome != "" {
		t.Errorf("collectionGroup aggregate items: HTTP %d outcome=%q body=%s, want 403 refused as today", st, d.plans.last.Outcome, body)
	}
}
