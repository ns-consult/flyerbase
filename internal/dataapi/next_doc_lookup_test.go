package dataapi

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
)

func nextDocDataRand(prefix string) string {
	return prefix + strconv.Itoa(1000+rand.IntN(900000))
}

func nextDocImportData(t *testing.T, lines ...string) (*rules.RuleSet, *firestore.Manifest) {
	t.Helper()
	src := "rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n" +
		strings.Join(lines, "\n") + "\n  }\n}\n"
	res, err := firestore.Translate(src, firestore.DefaultOptions())
	if err != nil {
		t.Fatalf("Translate failed: %v\n%s", err, src)
	}
	if r := res.Report; len(r.Issues) > 0 || r.Translated != r.Allows {
		t.Fatalf("import translated %d of %d allows, want all:\n%s\n%s", r.Translated, r.Allows, r.Markdown(), src)
	}
	dir := t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		t.Fatal(err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatalf("rules.LoadDir failed: %v\n%s\n%s", err, res.Schema, res.Policies)
	}
	m, err := firestore.LoadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	return rs, m
}

// TestNextDocDataAPIBatchesAndQueries checks Data API enforcement for chained
// lookups, put-together paths, getAfter()/existsAfter() with claims across
// multi-write batches, delegated agents, cross-collection isolation, and list
// queries (filtering only allowed documents or refusing, and refusing
// unverified aggregations on document-dependent rules).
func TestNextDocDataAPIBatchesAndQueries(t *testing.T) {
	u1 := nextDocDataRand("u")
	u2 := nextDocDataRand("u")
	oOpen := nextDocDataRand("open")
	oClosed := nextDocDataRand("closed")
	oBatch := nextDocDataRand("batch")
	jBatch := nextDocDataRand("job")
	tmGood := nextDocDataRand("tm")
	tmBad := nextDocDataRand("tmbad")
	secretColl := nextDocDataRand("secret")
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

	const base = "/databases/$(database)/documents/"
	rs, m := nextDocImportData(t,
		`match /orgs/{id} { allow create, update, delete: if true; }`,
		`match /jobs/{id} { allow create, update, delete: if true; }`,
		`match /`+secretColl+`/{id} { allow create: if true; }`,
		// Chained lookups (doc-independent and doc-dependent, positive and negated).
		`match /chain_docs/{id} {`,
		`  allow read: if get(`+base+`orgs/$(get(`+base+`users/$(request.auth.uid)).data.org)).data.open == true;`,
		`}`,
		`match /chain_claim/{id} {`,
		`  allow get: if get(`+base+`orgs/$(get(`+base+`users/$(request.auth.token.userId)).data.org)).data.open == true;`,
		`}`,
		`match /chain_per_doc/{id} {`,
		`  allow read: if get(`+base+`orgs/$(get(`+base+`users/$(resource.data.owner)).data.org)).data.open == true;`,
		`}`,
		`match /chain_per_doc_nex/{id} {`,
		`  allow read: if !exists(`+base+`orgs/$(get(`+base+`users/$(resource.data.owner)).data.org));`,
		`}`,
		`match /chain_per_doc_or/{id} {`,
		`  allow read: if resource.data.public == true || !exists(`+base+`orgs/$(get(`+base+`users/$(resource.data.owner)).data.org));`,
		`}`,
		// Put-together paths (doc-independent and doc-dependent, positive and negated).
		`match /join_docs/{id} {`,
		`  allow read: if exists(`+base+`members/$(request.auth.uid + '_' + request.auth.token.team));`,
		`  allow create: if exists(`+base+`members/$(request.auth.uid + '_' + request.resource.data.team));`,
		`}`,
		`match /join_per_doc/{id} {`,
		`  allow read: if exists(`+base+`members/$(request.auth.uid + '_' + resource.data.team));`,
		`}`,
		`match /join_per_doc_nex/{id} {`,
		`  allow read: if !exists(`+base+`blocks/$(request.auth.uid + '_' + resource.data.team));`,
		`}`,
		// getAfter() and existsAfter() with top-level and nested claims in batches.
		`match /batch_create/{id} {`,
		`  allow create: if existsAfter(`+base+`orgs/$(request.auth.token.org)) && getAfter(`+base+`orgs/$(request.auth.token.org)).data.ready == true;`,
		`}`,
		`match /batch_update/{id} {`,
		`  allow update: if get(`+base+`orgs/$(request.auth.token.org)).data.ready == false && getAfter(`+base+`orgs/$(request.auth.token.org)).data.ready == true;`,
		`}`,
		`match /batch_delete/{id} {`,
		`  allow create: if !existsAfter(`+base+`orgs/$(request.auth.token.org));`,
		`}`,
		`match /batch_nested/{id} {`,
		`  allow create: if getAfter(`+base+`jobs/$(request.auth.token.job.id)).data.ready == true;`,
		`}`,
	)

	baseDocs := map[string]map[string]any{
		"users/" + u1:                  {"org": oOpen},
		"users/" + u2:                  {"org": oClosed},
		"users/u_miss":                 {"org": nextDocDataRand("no")},
		"users/u_escape":               {"org": "../" + secretColl + "/s1"},
		"orgs/" + oOpen:                {"open": true, "ready": true},
		"orgs/" + oClosed:              {"open": false, "ready": false},
		secretColl + "/s1":             {"open": true, "ready": true},
		"members/" + u1 + "_" + tmGood: {"role": "editor"},
		"blocks/" + u1 + "_" + tmBad:   {"blocked": true},
		"batch_update/bu1":             {"v": 1},
		"chain_docs/c1":                {"v": 1},
		"join_docs/j1":                 {"v": 1},
	}

	ask := func(c FirestoreCase) bool {
		t.Helper()
		if err := c.Check(); err != nil {
			t.Fatalf("invalid case: %v", err)
		}
		return AskFirestoreRules(t.Context(), rs, m, c, now)
	}

	// 1. Multi-write batch with getAfter()/existsAfter() + claim (both write orders!).
	wOrgCreate := FirestoreWrite{Op: "create", Path: "orgs/" + oBatch, Data: map[string]any{"ready": true}}
	wItemCreate := FirestoreWrite{Op: "create", Path: "batch_create/i1", Data: map[string]any{"v": 1}}
	for _, tc := range []struct {
		label  string
		writes []FirestoreWrite
	}{
		{"org_first", []FirestoreWrite{wOrgCreate, wItemCreate}},
		{"item_first", []FirestoreWrite{wItemCreate, wOrgCreate}},
	} {
		if !ask(FirestoreCase{UID: u1, Claims: map[string]any{"org": oBatch}, Documents: baseDocs, Writes: tc.writes}) {
			t.Errorf("batch_create (%s) denied, want allow", tc.label)
		}
	}
	// Batch without creating org must be denied.
	if ask(FirestoreCase{UID: u1, Claims: map[string]any{"org": oBatch}, Documents: baseDocs, Writes: []FirestoreWrite{wItemCreate}}) {
		t.Error("batch_create without org write allowed, want deny")
	}
	// Batch updating org ready=false -> ready=true alongside batch_update/bu1.
	wOrgReady := FirestoreWrite{Op: "update", Path: "orgs/" + oClosed, Data: map[string]any{"ready": true}}
	wItemUpd := FirestoreWrite{Op: "update", Path: "batch_update/bu1", Data: map[string]any{"v": 2}}
	if !ask(FirestoreCase{UID: u1, Claims: map[string]any{"org": oClosed}, Documents: baseDocs, Writes: []FirestoreWrite{wItemUpd, wOrgReady}}) {
		t.Error("batch_update (before false, after true in batch) denied, want allow")
	}
	if ask(FirestoreCase{UID: u1, Claims: map[string]any{"org": oClosed}, Documents: baseDocs, Writes: []FirestoreWrite{wItemUpd}}) {
		t.Error("batch_update without org update allowed, want deny")
	}
	// Batch deleting org alongside !existsAfter check.
	wOrgDel := FirestoreWrite{Op: "delete", Path: "orgs/" + oOpen}
	wAfterDel := FirestoreWrite{Op: "create", Path: "batch_delete/i1", Data: map[string]any{"v": 1}}
	if !ask(FirestoreCase{UID: u1, Claims: map[string]any{"org": oOpen}, Documents: baseDocs, Writes: []FirestoreWrite{wAfterDel, wOrgDel}}) {
		t.Error("batch_delete (!existsAfter after deleting org in batch) denied, want allow")
	}
	if ask(FirestoreCase{UID: u1, Claims: map[string]any{"org": oOpen}, Documents: baseDocs, Writes: []FirestoreWrite{wAfterDel}}) {
		t.Error("batch_delete without deleting org allowed, want deny")
	}
	// Missing claim / guest / list claim / map claim on !existsAfter MUST deny.
	for _, tc := range []struct {
		label  string
		uid    string
		claims map[string]any
	}{
		{"guest", "", nil},
		{"missing_claim", u1, map[string]any{}},
		{"list_claim", u1, map[string]any{"org": []any{oOpen}}},
		{"map_claim", u1, map[string]any{"org": map[string]any{"id": oOpen}}},
	} {
		if ask(FirestoreCase{UID: tc.uid, Claims: tc.claims, Documents: baseDocs, Writes: []FirestoreWrite{wAfterDel}}) {
			t.Errorf("batch_delete (!existsAfter) with %s allowed, want deny", tc.label)
		}
	}
	// Traversal claim in batch cannot reach another collection even when created in the same batch.
	wSecret := FirestoreWrite{Op: "create", Path: secretColl + "/s2", Data: map[string]any{"ready": true}}
	if ask(FirestoreCase{UID: u1, Claims: map[string]any{"org": "../" + secretColl + "/s2"}, Documents: baseDocs, Writes: []FirestoreWrite{wSecret, wItemCreate}}) {
		t.Error("batch_create with ../ traversal claim reached another collection, want deny")
	}
	if !ask(FirestoreCase{UID: u1, Claims: map[string]any{"org": "../" + secretColl + "/s2"}, Documents: baseDocs, Writes: []FirestoreWrite{wSecret, wAfterDel}}) {
		t.Error("batch_delete (!existsAfter) with ../ traversal claim denied, want allow")
	}
	// Nested claim in batch.
	wJobCreate := FirestoreWrite{Op: "create", Path: "jobs/" + jBatch, Data: map[string]any{"ready": true}}
	wNestCreate := FirestoreWrite{Op: "create", Path: "batch_nested/i1", Data: map[string]any{"v": 1}}
	if !ask(FirestoreCase{UID: u1, Claims: map[string]any{"job": map[string]any{"id": jBatch}}, Documents: baseDocs, Writes: []FirestoreWrite{wNestCreate, wJobCreate}}) {
		t.Error("batch_nested (nested claim in batch) denied, want allow")
	}

	// Numeric, boolean, and null claims/fields resolve as document names (42, 7.5, true, false, null).
	namedCases := []struct {
		name string
		val  any
	}{
		{"42", 42},
		{"7.5", 7.5},
		{"true", true},
		{"false", false},
		{"null", nil},
	}
	for _, nc := range namedCases {
		wNamedOrg := FirestoreWrite{Op: "create", Path: "orgs/" + nc.name, Data: map[string]any{"ready": true}}
		if !ask(FirestoreCase{UID: u1, Claims: map[string]any{"org": nc.val}, Documents: baseDocs, Writes: []FirestoreWrite{wItemCreate, wNamedOrg}}) {
			t.Errorf("batch_create with named claim %s (%T) denied, want allow", nc.name, nc.val)
		}
		if ask(FirestoreCase{UID: u1, Claims: map[string]any{"org": nc.val}, Documents: baseDocs, Writes: []FirestoreWrite{wAfterDel, wNamedOrg}}) {
			t.Errorf("batch_delete (!existsAfter) with created named claim %s (%T) allowed, want deny", nc.name, nc.val)
		}
		chainDocs := map[string]map[string]any{
			"users/" + u1:     {"org": nc.val},
			"orgs/" + nc.name: {"open": true},
			"chain_docs/c1":   {"v": 1},
		}
		if !ask(FirestoreCase{UID: u1, Documents: chainDocs, Get: "chain_docs/c1"}) {
			t.Errorf("chain_docs get with named org %s (%T) denied, want allow", nc.name, nc.val)
		}
	}

	// 2. Chained and joined lookups through AskFirestoreRules.
	if !ask(FirestoreCase{UID: u1, Documents: baseDocs, Get: "chain_docs/c1"}) {
		t.Error("chain_docs get for u1 (open org) denied, want allow")
	}
	if ask(FirestoreCase{UID: "u_escape", Documents: baseDocs, Get: "chain_docs/c1"}) {
		t.Error("chain_docs get with ../ traversal org allowed, want deny")
	}
	if !ask(FirestoreCase{UID: u1, Claims: map[string]any{"team": tmGood}, Documents: baseDocs, Get: "join_docs/j1"}) {
		t.Error("join_docs get for member denied, want allow")
	}
	if !ask(FirestoreCase{UID: u1, Documents: baseDocs, Writes: []FirestoreWrite{{Op: "create", Path: "join_docs/j2", Data: map[string]any{"team": tmGood}}}}) {
		t.Error("join_docs create with valid team denied, want allow")
	}
	if ask(FirestoreCase{UID: u1, Documents: baseDocs, Writes: []FirestoreWrite{{Op: "create", Path: "join_docs/j2", Data: map[string]any{"team": 42}}}}) {
		t.Error("join_docs create with numeric team allowed, want deny")
	}

	// 3. Delegated agent must NOT get the agent's own claims for chained, joined, or getAfter paths.
	eng := rules.New(rs)
	eng.Loader = newCaseLoader(m, baseDocs)
	eng.Now = func() time.Time { return now }
	api := &API{Rules: eng, Firestore: m}
	ctx := context.WithValue(t.Context(), storedKey{}, baseDocs)

	agent := Principal{AuthType: event.AuthAgent, ID: "bot", OnBehalfOf: u1, Token: map[string]any{"userId": u1, "team": tmGood, "org": oOpen}}
	if _, err := api.decideFirestore(ctx, agent, "get", "chain_claim/c1", map[string]any{"v": 1}, nil, nil); !errors.Is(err, ErrDenied) {
		t.Errorf("delegated agent with own userId claim on chain_claim: err = %v, want ErrDenied", err)
	}
	if _, err := api.decideFirestore(ctx, agent, "get", "join_docs/j1", baseDocs["join_docs/j1"], nil, nil); !errors.Is(err, ErrDenied) {
		t.Errorf("delegated agent with own team claim on join_docs: err = %v, want ErrDenied", err)
	}
	afterCtx := withAfter(ctx, map[string]map[string]any{"orgs/" + oOpen: {"ready": true}}, nil)
	if _, err := api.decideFirestore(afterCtx, agent, "create", "batch_create/i1", nil, map[string]any{"v": 1}, nil); !errors.Is(err, ErrDenied) {
		t.Errorf("delegated agent with own org claim on batch_create: err = %v, want ErrDenied", err)
	}
	if _, err := api.decideFirestore(afterCtx, agent, "create", "batch_delete/i1", nil, map[string]any{"v": 1}, nil); !errors.Is(err, ErrDenied) {
		t.Errorf("delegated agent with own org claim on batch_delete (!existsAfter): err = %v, want ErrDenied", err)
	}

	// 4. List queries: doc-independent allows/denies accurately; doc-dependent either
	// refuses or returns ONLY allowed documents, and NEVER widens unverified aggregations.
	p1 := Principal{AuthType: event.AuthUser, ID: u1, UID: u1, Token: map[string]any{"team": tmGood}}
	p2 := Principal{AuthType: event.AuthUser, ID: u2, UID: u2, Token: map[string]any{"team": tmBad}}

	if _, err := api.planCollection(ctx, eng, p1, "chain_docs", ruleQuery{}); err != nil {
		t.Errorf("planCollection chain_docs for open-org user: %v, want allow", err)
	}
	if _, err := api.planCollection(ctx, eng, p2, "chain_docs", ruleQuery{}); !errors.Is(err, ErrDenied) {
		t.Errorf("planCollection chain_docs for closed-org user: %v, want ErrDenied", err)
	}
	if _, err := api.planCollection(ctx, eng, p1, "join_docs", ruleQuery{}); err != nil {
		t.Errorf("planCollection join_docs for member: %v, want allow", err)
	}
	if _, err := api.planCollection(ctx, eng, p2, "join_docs", ruleQuery{}); !errors.Is(err, ErrDenied) {
		t.Errorf("planCollection join_docs for non-member: %v, want ErrDenied", err)
	}

	// Unverified aggregation plans (without withEachChecked) MUST refuse document-dependent rules.
	for _, coll := range []string{"chain_per_doc", "chain_per_doc_nex", "join_per_doc", "join_per_doc_nex"} {
		if rf, err := api.planCollection(ctx, eng, p1, coll, ruleQuery{}); !errors.Is(err, ErrDenied) {
			t.Errorf("aggregation planCollection %s: rf=%+v err=%v, want ErrDenied", coll, rf, err)
		}
	}
	// Mixed OR rule (public == true || !exists(chained)): without withEachChecked, must either
	// refuse or report omitted permits (never pretend the chained branch is always false).
	if rf, err := api.planCollection(ctx, eng, p1, "chain_per_doc_or", ruleQuery{}); err == nil && len(rf.omitted) == 0 {
		t.Errorf("planCollection chain_per_doc_or without withEachChecked had no omitted permits (rf=%+v), planner ignored chained lookup", rf)
	}
	// With withEachChecked, !exists(chained) and !exists(joined) must allow per-doc filtering
	// (no error, no restrictive filter dropping allowed docs).
	for _, coll := range []string{"chain_per_doc_nex", "chain_per_doc_or", "join_per_doc_nex"} {
		rf, err := api.planCollection(withEachChecked(ctx), eng, p1, coll, ruleQuery{})
		if err != nil {
			t.Errorf("planCollection(withEachChecked) %s: err=%v, want nil so mixed collection can be filtered per doc", coll, err)
		}
		if rf.pred != nil {
			t.Errorf("planCollection(withEachChecked) %s: pred=%v, want nil so non-public docs allowed by !exists are not dropped", coll, rf.pred)
		}
	}

	// List query simulation (planCollection with withEachChecked + mayList): must either be
	// refused (ErrDenied) or return ONLY the documents that the rule allows.
	type listCase struct {
		coll string
		docs []projection.Doc
		want []bool
	}
	listCases := []listCase{
		{
			coll: "chain_per_doc",
			docs: []projection.Doc{
				{Path: "chain_per_doc/ok", Data: map[string]any{"owner": u1}},
				{Path: "chain_per_doc/closed", Data: map[string]any{"owner": u2}},
				{Path: "chain_per_doc/escape", Data: map[string]any{"owner": "u_escape"}},
				{Path: "chain_per_doc/miss", Data: map[string]any{"owner": "nobody"}},
			},
			want: []bool{true, false, false, false},
		},
		{
			coll: "chain_per_doc_nex",
			docs: []projection.Doc{
				{Path: "chain_per_doc_nex/exists", Data: map[string]any{"owner": u1}},
				{Path: "chain_per_doc_nex/missing_org", Data: map[string]any{"owner": "u_miss"}},
				{Path: "chain_per_doc_nex/escape", Data: map[string]any{"owner": "u_escape"}},
				{Path: "chain_per_doc_nex/missing_user", Data: map[string]any{"owner": "nobody"}},
			},
			want: []bool{false, true, true, false},
		},
		{
			coll: "chain_per_doc_or",
			docs: []projection.Doc{
				{Path: "chain_per_doc_or/pub_exists", Data: map[string]any{"public": true, "owner": u1}},
				{Path: "chain_per_doc_or/priv_exists", Data: map[string]any{"public": false, "owner": u1}},
				{Path: "chain_per_doc_or/priv_missing_org", Data: map[string]any{"public": false, "owner": "u_miss"}},
				{Path: "chain_per_doc_or/priv_missing_user", Data: map[string]any{"public": false, "owner": "nobody"}},
			},
			want: []bool{true, false, true, false},
		},
		{
			coll: "join_per_doc",
			docs: []projection.Doc{
				{Path: "join_per_doc/ok", Data: map[string]any{"team": tmGood}},
				{Path: "join_per_doc/bad", Data: map[string]any{"team": tmBad}},
				{Path: "join_per_doc/num", Data: map[string]any{"team": 42}},
				{Path: "join_per_doc/miss", Data: map[string]any{}},
			},
			want: []bool{true, false, false, false},
		},
		{
			coll: "join_per_doc_nex",
			docs: []projection.Doc{
				{Path: "join_per_doc_nex/ok", Data: map[string]any{"team": tmGood}},
				{Path: "join_per_doc_nex/blocked", Data: map[string]any{"team": tmBad}},
				{Path: "join_per_doc_nex/slash", Data: map[string]any{"team": "a/b"}},
				{Path: "join_per_doc_nex/num", Data: map[string]any{"team": 42}},
				{Path: "join_per_doc_nex/miss", Data: map[string]any{}},
			},
			want: []bool{true, false, true, false, false},
		},
	}
	for _, lc := range listCases {
		// Direct per-document mayList must match the exact Firestore answer for every doc.
		may, err := api.mayList(ctx, p1, "", lc.docs, nil)
		if err != nil {
			t.Fatalf("mayList %s: %v", lc.coll, err)
		}
		if !slices.Equal(may, lc.want) {
			t.Errorf("mayList %s = %v, want %v", lc.coll, may, lc.want)
		}
		// Planning with withEachChecked must either return ErrDenied or succeed with no error.
		if _, err := api.planCollection(withEachChecked(ctx), eng, p1, lc.coll, ruleQuery{}); err != nil && !errors.Is(err, ErrDenied) {
			t.Errorf("planCollection(withEachChecked) %s: unexpected err %v", lc.coll, err)
		}
	}
}

// TestNextDocDemo prints a deterministic before/after demonstration of
// importing and evaluating chained document lookups, put-together paths, and
// getAfter() with a claim in a batch.
func TestNextDocDemo(t *testing.T) {
	const rulesSrc = `rules_version = '2';
service cloud.firestore {
  match /databases/{database}/documents {
    match /orgs/{id} {
      allow create: if true;
    }
    match /projects/{id} {
      allow get: if get(/databases/$(database)/documents/orgs/$(get(/databases/$(database)/documents/users/$(request.auth.uid)).data.org)).data.open == true;
    }
    match /notes/{id} {
      allow get: if exists(/databases/$(database)/documents/members/$(request.auth.uid + '_' + resource.data.team));
    }
    match /invites/{id} {
      allow create: if getAfter(/databases/$(database)/documents/orgs/$(request.auth.token.org)).data.open == true;
    }
  }
}
`
	res, err := firestore.Translate(rulesSrc, firestore.DefaultOptions())
	if err != nil {
		t.Fatalf("Translate failed: %v", err)
	}
	dir := t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		t.Fatal(err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatalf("rules.LoadDir failed: %v", err)
	}
	m, err := firestore.LoadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}

	fmt.Printf("import: %d/%d translated, %d dropped\n", res.Report.Translated, res.Report.Allows, res.Report.Dropped)

	docs := map[string]map[string]any{
		"users/alice":       {"org": "acme"},
		"orgs/acme":         {"open": true},
		"members/alice_eng": {"role": "editor"},
		"projects/p1":       {"name": "roadmap"},
		"notes/n1":          {"team": "eng"},
	}
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	verdict := func(ok bool) string {
		if ok {
			return "allowed"
		}
		return "refused"
	}

	chainedOK := AskFirestoreRules(t.Context(), rs, m, FirestoreCase{
		UID: "alice", Documents: docs, Get: "projects/p1",
	}, now)
	fmt.Printf("get projects/p1 (user -> org open)         -> %s\n", verdict(chainedOK))

	joinedOK := AskFirestoreRules(t.Context(), rs, m, FirestoreCase{
		UID: "alice", Documents: docs, Get: "notes/n1",
	}, now)
	fmt.Printf("get notes/n1 (uid + '_' + team)            -> %s\n", verdict(joinedOK))

	batchOK := AskFirestoreRules(t.Context(), rs, m, FirestoreCase{
		UID:       "alice",
		Claims:    map[string]any{"org": "beta"},
		Documents: docs,
		Writes: []FirestoreWrite{
			{Op: "create", Path: "invites/i1", Data: map[string]any{"to": "bob"}},
			{Op: "create", Path: "orgs/beta", Data: map[string]any{"open": true}},
		},
	}, now)
	fmt.Printf("batch create invites/i1 + orgs/beta (claim)-> %s\n", verdict(batchOK))

	if res.Report.Translated != 4 || res.Report.Dropped != 0 {
		t.Fatalf("expected 4/4 translated, got %d/%d translated, %d dropped", res.Report.Translated, res.Report.Allows, res.Report.Dropped)
	}
	if !chainedOK || !joinedOK || !batchOK {
		t.Fatalf("expected all three checks to be allowed, got chained=%v joined=%v batch=%v", chainedOK, joinedOK, batchOK)
	}
}
