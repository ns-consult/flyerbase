package firestore_test

import (
	"context"
	"fmt"
	"math/rand/v2"
	"strconv"
	"strings"
	"testing"

	"github.com/cedar-policy/cedar-go/types"

	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
)

type nextDocEnv struct {
	t      *testing.T
	res    *firestore.Result
	rs     *rules.RuleSet
	m      *firestore.Manifest
	docs   map[string]map[string]any
	types  map[string]map[string]string
	loader *nextDocLoader
	eng    *rules.Engine
	src    string
}

type nextDocLoader struct {
	collections map[string]string
	docs        map[string]map[string]any
	loads       map[string]int
}

func (l *nextDocLoader) Load(_ context.Context, uid types.EntityUID) (*rules.Loaded, error) {
	coll, ok := l.collections[string(uid.Type)]
	if !ok {
		return nil, nil
	}
	path := coll + "/" + string(uid.ID)
	l.loads[path]++
	doc, ok := l.docs[path]
	if !ok {
		return nil, nil
	}
	return &rules.Loaded{
		Attrs:   doc,
		Parents: []types.EntityUID{types.NewEntityUID("Collection", types.String(coll))},
	}, nil
}

func nextDocRand(prefix string) string {
	return prefix + strconv.Itoa(1000+rand.IntN(900000))
}

func newNextDocEnv(t *testing.T, allowIssues bool, lines ...string) *nextDocEnv {
	t.Helper()
	src := "rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n" +
		strings.Join(lines, "\n") + "\n  }\n}\n"
	res, err := firestore.Translate(src, firestore.DefaultOptions())
	if err != nil {
		t.Fatalf("Translate failed: %v\n%s", err, src)
	}
	if !allowIssues {
		if r := res.Report; len(r.Issues) > 0 || r.Translated != r.Allows {
			t.Fatalf("import translated %d of %d allows, want all:\n%s\n%s", r.Translated, r.Allows, r.Markdown(), src)
		}
	}
	dir := t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		t.Fatalf("WriteDir failed: %v", err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatalf("rules.LoadDir failed: %v\n%s\n%s", err, res.Schema, res.Policies)
	}
	m, err := firestore.LoadManifest(dir)
	if err != nil {
		t.Fatalf("LoadManifest failed: %v", err)
	}
	colls := map[string]string{}
	for _, ti := range m.Types {
		if ti.Collection != "" {
			colls[ti.Name] = ti.Collection
		}
	}
	docs := map[string]map[string]any{}
	loader := &nextDocLoader{collections: colls, docs: docs, loads: map[string]int{}}
	eng := rules.New(rs)
	eng.Loader = loader
	return &nextDocEnv{
		t:      t,
		res:    res,
		rs:     rs,
		m:      m,
		docs:   docs,
		types:  map[string]map[string]string{},
		loader: loader,
		eng:    eng,
		src:    src,
	}
}

func (e *nextDocEnv) userRef(uid string, token map[string]any) rules.Ref {
	if uid == "" {
		return rules.Ref{Type: "Guest", ID: "anonymous", Properties: map[string]any{}}
	}
	tok := token
	if tok == nil {
		tok = map[string]any{}
	}
	return rules.Ref{
		Type: "User",
		ID:   uid,
		Properties: map[string]any{
			"uid":           uid,
			"roles":         []any{},
			"emailVerified": true,
			"token":         e.m.ShapeToken(tok),
		},
	}
}

func (e *nextDocEnv) evalOp(action string, op firestore.Op) bool {
	e.t.Helper()
	e.loader.loads = map[string]int{}
	ref, rctx, err := e.m.Request(op)
	if err != nil {
		e.t.Fatalf("Manifest.Request(%s): %v", op.Path, err)
	}
	d, err := e.eng.Evaluate(context.Background(), rules.Request{
		Subject:  e.userRef(op.UID, op.Token),
		Action:   action,
		Resource: ref,
		Context:  rctx,
	})
	if err != nil {
		e.t.Fatalf("Engine.Evaluate(%s %s): %v", action, op.Path, err)
	}
	return d.Allow
}

func (e *nextDocEnv) eval(action, uid string, token map[string]any, path string, old, next map[string]any) bool {
	e.t.Helper()
	return e.evalOp(action, firestore.Op{
		Path:      path,
		Old:       old,
		Next:      next,
		UID:       uid,
		Token:     token,
		Read:      func(p string) (map[string]any, error) { return e.docs[p], nil },
		ReadTypes: func(p string) map[string]string { return e.types[p] },
	})
}

func (e *nextDocEnv) evalAfter(action, uid string, token map[string]any, path string, old, next map[string]any, after map[string]map[string]any) bool {
	e.t.Helper()
	return e.evalOp(action, firestore.Op{
		Path:      path,
		Old:       old,
		Next:      next,
		UID:       uid,
		Token:     token,
		After:     after,
		Read:      func(p string) (map[string]any, error) { return e.docs[p], nil },
		ReadTypes: func(p string) map[string]string { return e.types[p] },
	})
}

func (e *nextDocEnv) plan(coll, uid string, token map[string]any) rules.Plan {
	e.t.Helper()
	e.loader.loads = map[string]int{}
	op := firestore.Op{
		UID:       uid,
		Token:     token,
		Read:      func(p string) (map[string]any, error) { return e.docs[p], nil },
		ReadTypes: func(p string) map[string]string { return e.types[p] },
	}
	req, err := e.m.PlanQuery(coll, op)
	if err != nil {
		e.t.Fatalf("Manifest.PlanQuery(%s): %v", coll, err)
	}
	top := strings.SplitN(coll, "/", 2)[0]
	req.Subject = e.userRef(uid, token)
	req.Parents = []rules.Ref{{Type: "Collection", ID: top}}
	p, err := e.eng.Plan(context.Background(), req)
	if err != nil {
		e.t.Fatalf("Engine.Plan(%s): %v", coll, err)
	}
	return p
}

// TestNextDocChainedLookups checks get() and exists() paths whose segments
// come from a field (at any depth) of a looked-up document, through helper
// functions and let bindings, across chains of 2 to 5 documents, and verifies
// that a 6-document chain stays in the report as untranslated.
func TestNextDocChainedLookups(t *testing.T) {
	u1 := nextDocRand("u")
	u2 := nextDocRand("u")
	admin := nextDocRand("adm")
	usersColl := nextDocRand("usr")
	orgsColl := nextDocRand("org")
	teamsColl := nextDocRand("tm")
	oOpen := nextDocRand("open")
	oClosed := nextDocRand("closed")
	oMissing := nextDocRand("miss")
	oNew := nextDocRand("neworg")
	tmGood := nextDocRand("tmgood")
	tmBad := nextDocRand("tmbad")
	s1 := nextDocRand("s1")
	s2 := nextDocRand("s2")
	s3 := nextDocRand("s3")
	s4 := nextDocRand("s4")
	s5 := nextDocRand("s5")
	s5Closed := nextDocRand("s5c")

	base := "/databases/$(database)/documents/"
	userPath := base + usersColl + "/$(request.auth.uid)"

	chain4 := base + "hop4/$(get(" + base + "hop3/$(get(" + base + "hop2/$(get(" + base + "hop1/$(request.auth.uid)).data.next)).data.next)).data.next)"
	chain5 := base + "hop5/$(get(" + chain4 + ").data.next)"

	env := newNextDocEnv(t, false,
		`function userDoc() { return get(`+userPath+`); }`,
		`function userOrg() { let u = get(`+userPath+`).data; return u.org; }`,
		`function orgDoc() { let oid = userOrg(); return get(`+base+orgsColl+`/$(oid)); }`,
		`function orgPath() { let oid = get(`+userPath+`).data.org; return `+base+orgsColl+`/$(oid); }`,
		`function orgHasMember(oid) { return exists(`+base+orgsColl+`/$(oid)/members/$(request.auth.uid)); }`,
		`function fiveHopViaLet() {`,
		`  let a = get(`+base+`hop1/$(request.auth.uid)).data.next;`,
		`  let b = get(`+base+`hop2/$(a)).data.next;`,
		`  let c = get(`+base+`hop3/$(b)).data.next;`,
		`  let d = get(`+base+`hop4/$(c)).data.next;`,
		`  return get(`+base+`hop5/$(d));`,
		`}`,
		// 2-doc direct, nested field (2 & 3 levels), bracket syntax, middle segment, multi-segment.
		`match /two_direct/{id} {`,
		`  allow get: if get(`+base+orgsColl+`/$(get(`+userPath+`).data.org)).data.open == true;`,
		`  allow create: if exists(`+base+orgsColl+`/$(get(`+base+usersColl+`/$(request.resource.data.owner)).data.org));`,
		`  allow update: if get(`+base+orgsColl+`/$(get(`+base+usersColl+`/$(resource.data.owner)).data.org)).data.open == true;`,
		`  allow delete: if !(get(`+base+orgsColl+`/$(get(`+userPath+`).data.org)).data.locked == true);`,
		`}`,
		`match /two_nested/{id} {`,
		`  allow get: if get(`+base+orgsColl+`/$(get(`+userPath+`).data.profile.org)).data.open == true;`,
		`  allow update: if get(`+base+orgsColl+`/$(get(`+userPath+`).data.a.b.c)).data.tier >= 2;`,
		`  allow delete: if exists(`+base+orgsColl+`/$(get(`+userPath+`).data['meta']['org-id']));`,
		`}`,
		`match /two_mid_and_multi/{id} {`,
		`  allow get: if exists(`+base+orgsColl+`/$(get(`+userPath+`).data.org)/members/$(request.auth.uid));`,
		`  allow update: if exists(`+base+orgsColl+`/$(get(`+userPath+`).data.org)/`+teamsColl+`/$(get(`+userPath+`).data.team));`,
		`}`,
		`match /two_from_sources/{id} {`,
		`  allow get: if get(`+base+orgsColl+`/$(get(`+base+`projects/$(id)).data.org)).data.open == true;`,
		`  allow update: if get(`+base+orgsColl+`/$(get(`+base+usersColl+`/$(request.auth.token.userId)).data.org)).data.open == true;`,
		`  allow delete: if get(`+base+orgsColl+`/$(get(`+base+`config/main).data.defaultOrg)).data.open == true;`,
		`}`,
		`match /two_fn_let/{id} {`,
		`  allow get: if orgDoc().data.open == true;`,
		`  allow create: if orgHasMember(userDoc().data.org);`,
		`  allow update: if exists(`+base+orgsColl+`/$(userOrg()));`,
		`  allow delete: if !exists(`+base+orgsColl+`/$(userOrg()));`,
		`}`,
		`match /two_path_and_vals/{id} {`,
		`  allow get: if get(orgPath()).data.label.trim() == 'ok' && get(orgPath()).data.tags.size() == 2 && get(orgPath()).data.tags.toSet().size() == 2;`,
		`}`,
		`match /distinct_chains/{id} {`,
		`  allow get: if get(`+base+orgsColl+`/$(get(`+userPath+`).data.primaryOrg)).data.open == true && !exists(`+base+orgsColl+`/$(get(`+userPath+`).data.blockedOrg));`,
		`}`,
		// Lexical-order chain: many lookups in the same match so r10+ depends on an earlier rN.
		`match /lex_order/{id} {`,
		`  allow get: if exists(`+base+`pad1/$(request.auth.uid)) || exists(`+base+`pad2/$(request.auth.uid)) || exists(`+base+`pad3/$(request.auth.uid)) || exists(`+base+`pad4/$(request.auth.uid)) || exists(`+base+`pad5/$(request.auth.uid)) || exists(`+base+`pad6/$(request.auth.uid)) || exists(`+base+`pad7/$(request.auth.uid)) || exists(`+base+`pad8/$(request.auth.uid)) || exists(`+base+`pad9/$(request.auth.uid)) || get(`+base+orgsColl+`/$(get(`+base+usersColl+`/$(request.auth.uid)).data.org)).data.open == true;`,
		`}`,
		// 3, 4, and 5 document chains (get, exists, !exists, nested hop field, and via let).
		`match /chain3/{id} {`,
		`  allow get: if get(`+base+`hop3/$(get(`+base+`hop2/$(get(`+base+`hop1/$(request.auth.uid)).data.next)).data.meta.next)).data.ok == true;`,
		`}`,
		`match /chain4/{id} {`,
		`  allow get: if get(`+chain4+`).data.ok == true;`,
		`}`,
		`match /chain5/{id} {`,
		`  allow get: if get(`+chain5+`).data.ok == true;`,
		`  allow create: if exists(`+chain5+`);`,
		`  allow update: if !exists(`+chain5+`);`,
		`  allow delete: if fiveHopViaLet().data.ok == true;`,
		`}`,
		// Self-lookup on create: target org does not exist yet -> !exists allows;
		// self as intermediate doc on create -> missing on the way -> error -> denies.
		`match /`+orgsColl+`/{id} {`,
		`  allow create: if !exists(`+base+orgsColl+`/$(get(`+userPath+`).data.org));`,
		`}`,
		`match /self_mid/{id} {`,
		`  allow create: if !exists(`+base+orgsColl+`/$(get(`+base+`self_mid/$(id)).data.org));`,
		`}`,
	)

	ef := env.m.EntitiesFlag()
	for _, want := range []string{"=" + usersColl, "=" + orgsColl, "=hop1", "=hop5"} {
		if !strings.Contains(ef, want) {
			t.Errorf("EntitiesFlag() = %q, missing %q", ef, want)
		}
	}

	env.docs[usersColl+"/"+u1] = map[string]any{
		"org":        oOpen,
		"team":       tmGood,
		"primaryOrg": oOpen,
		"blockedOrg": oMissing,
		"profile":    map[string]any{"org": oOpen},
		"a":          map[string]any{"b": map[string]any{"c": oOpen}},
		"meta":       map[string]any{"org-id": oOpen},
	}
	env.docs[usersColl+"/"+u2] = map[string]any{
		"org":        oClosed,
		"team":       tmBad,
		"primaryOrg": oOpen,
		"blockedOrg": oClosed,
		"profile":    map[string]any{"org": oClosed},
		"a":          map[string]any{"b": map[string]any{"c": oClosed}},
		"meta":       map[string]any{"org-id": oMissing},
	}
	env.docs[orgsColl+"/"+oOpen] = map[string]any{"open": true, "locked": false, "tier": 3, "label": " ok ", "tags": []any{"a", "b"}}
	env.docs[orgsColl+"/"+oClosed] = map[string]any{"open": false, "locked": true, "tier": 1, "label": " no ", "tags": []any{"a"}}
	env.docs[orgsColl+"/"+oOpen+"/members/"+u1] = map[string]any{"role": "member"}
	env.docs[orgsColl+"/"+oOpen+"/"+teamsColl+"/"+tmGood] = map[string]any{"ok": true}
	env.docs["projects/p1"] = map[string]any{"org": oOpen}
	env.docs["projects/p2"] = map[string]any{"org": oClosed}
	env.docs["config/main"] = map[string]any{"defaultOrg": oOpen}

	env.docs["hop1/"+u1] = map[string]any{"next": s2}
	env.docs["hop2/"+s2] = map[string]any{"next": s3, "meta": map[string]any{"next": s3}}
	env.docs["hop3/"+s3] = map[string]any{"next": s4, "ok": true}
	env.docs["hop4/"+s4] = map[string]any{"next": s5, "ok": true}
	env.docs["hop5/"+s5] = map[string]any{"ok": true}
	env.docs["hop1/"+u2] = map[string]any{"next": s1}
	env.docs["hop2/"+s1] = map[string]any{"next": s3}
	env.docs["hop5/"+s5Closed] = map[string]any{"ok": false}

	doc := map[string]any{"owner": u1}
	docClosed := map[string]any{"owner": u2}

	// 2-doc direct, create, update, delete.
	if !env.eval("get", u1, nil, "two_direct/d1", doc, nil) {
		t.Error("two_direct get (open org) denied, want allow")
	}
	if env.eval("get", u2, nil, "two_direct/d1", doc, nil) {
		t.Error("two_direct get (closed org) allowed, want deny")
	}
	if !env.eval("create", u1, nil, "two_direct/d2", nil, map[string]any{"owner": u1}) {
		t.Error("two_direct create via request.resource.data.owner denied, want allow")
	}
	if env.eval("create", u1, nil, "two_direct/d2", nil, map[string]any{"owner": "nobody"}) {
		t.Error("two_direct create with missing owner user doc allowed, want deny")
	}
	if !env.eval("update", u1, nil, "two_direct/d1", doc, doc) {
		t.Error("two_direct update via resource.data.owner denied, want allow")
	}
	if env.eval("update", u1, nil, "two_direct/d1", docClosed, docClosed) {
		t.Error("two_direct update with closed owner org allowed, want deny")
	}
	if !env.eval("delete", u1, nil, "two_direct/d1", doc, nil) {
		t.Error("two_direct delete (unlocked org) denied, want allow")
	}
	if env.eval("delete", u2, nil, "two_direct/d1", doc, nil) {
		t.Error("two_direct delete (locked org) allowed, want deny")
	}

	// Nested intermediate fields (2 and 3 levels, bracket syntax).
	if !env.eval("get", u1, nil, "two_nested/d1", doc, nil) {
		t.Error("two_nested get (2-level profile.org) denied, want allow")
	}
	if env.eval("get", u2, nil, "two_nested/d1", doc, nil) {
		t.Error("two_nested get (2-level closed) allowed, want deny")
	}
	if !env.eval("update", u1, nil, "two_nested/d1", doc, doc) {
		t.Error("two_nested update (3-level a.b.c tier>=2) denied, want allow")
	}
	if env.eval("update", u2, nil, "two_nested/d1", doc, doc) {
		t.Error("two_nested update (3-level tier 1) allowed, want deny")
	}
	if !env.eval("delete", u1, nil, "two_nested/d1", doc, nil) {
		t.Error("two_nested delete (bracket meta['org-id']) denied, want allow")
	}
	if env.eval("delete", u2, nil, "two_nested/d1", doc, nil) {
		t.Error("two_nested delete (missing target org) allowed, want deny")
	}

	// Middle segment and two chained segments in one path.
	if !env.eval("get", u1, nil, "two_mid_and_multi/d1", doc, nil) {
		t.Error("two_mid_and_multi get denied, want allow")
	}
	if env.eval("get", u2, nil, "two_mid_and_multi/d1", doc, nil) {
		t.Error("two_mid_and_multi get for non-member allowed, want deny")
	}
	if !env.eval("update", u1, nil, "two_mid_and_multi/d1", doc, doc) {
		t.Error("two_mid_and_multi update (2 chained segments) denied, want allow")
	}
	if env.eval("update", u2, nil, "two_mid_and_multi/d1", doc, doc) {
		t.Error("two_mid_and_multi update (missing team) allowed, want deny")
	}

	// Chain base from path wildcard, claim, and literal doc.
	if !env.eval("get", u1, nil, "two_from_sources/p1", doc, nil) {
		t.Error("two_from_sources get via wildcard id denied, want allow")
	}
	if env.eval("get", u1, nil, "two_from_sources/p2", doc, nil) {
		t.Error("two_from_sources get via wildcard closed org allowed, want deny")
	}
	if !env.eval("update", u1, map[string]any{"userId": u1}, "two_from_sources/p1", doc, doc) {
		t.Error("two_from_sources update via claim denied, want allow")
	}
	if env.eval("update", u1, map[string]any{"userId": u2}, "two_from_sources/p1", doc, doc) {
		t.Error("two_from_sources update via closed-org claim allowed, want deny")
	}
	if !env.eval("delete", u1, nil, "two_from_sources/p1", doc, nil) {
		t.Error("two_from_sources delete via literal config/main denied, want allow")
	}

	// Helper functions and let bindings.
	if !env.eval("get", u1, nil, "two_fn_let/d1", doc, nil) {
		t.Error("two_fn_let get (orgDoc) denied, want allow")
	}
	if !env.eval("create", u1, nil, "two_fn_let/d2", nil, doc) {
		t.Error("two_fn_let create (orgHasMember(userDoc().data.org)) denied, want allow")
	}
	if !env.eval("update", u1, nil, "two_fn_let/d1", doc, doc) {
		t.Error("two_fn_let update (exists via userOrg) denied, want allow")
	}
	if env.eval("delete", u1, nil, "two_fn_let/d1", doc, nil) {
		t.Error("two_fn_let delete (!exists existing org) allowed, want deny")
	}
	uMissOrg := nextDocRand("umiss")
	env.docs[usersColl+"/"+uMissOrg] = map[string]any{"org": oMissing}
	if !env.eval("delete", uMissOrg, nil, "two_fn_let/d1", doc, nil) {
		t.Error("two_fn_let delete (!exists missing org) denied, want allow")
	}

	// Path-returning helper + trim() and size() on a chained get() document.
	if !env.eval("get", u1, nil, "two_path_and_vals/d1", doc, nil) {
		t.Error("two_path_and_vals get (orgPath + trim + size) denied, want allow")
	}
	if env.eval("get", u2, nil, "two_path_and_vals/d1", doc, nil) {
		t.Error("two_path_and_vals get (wrong label/size) allowed, want deny")
	}

	// Distinct chains in one rule do not collide.
	if !env.eval("get", u1, nil, "distinct_chains/d1", doc, nil) {
		t.Error("distinct_chains get (primary open, blocked missing) denied, want allow")
	}
	if env.eval("get", u2, nil, "distinct_chains/d1", doc, nil) {
		t.Error("distinct_chains get (blocked exists) allowed, want deny")
	}
	// Lexical-order chain (r10+ depending on earlier rN) resolves in dependency order.
	if !env.eval("get", u1, nil, "lex_order/d1", doc, nil) {
		t.Error("lex_order get (open org) denied, want allow")
	}
	if env.eval("get", u2, nil, "lex_order/d1", doc, nil) {
		t.Error("lex_order get (closed org) allowed, want deny")
	}

	// 3, 4, and 5 document chains.
	if !env.eval("get", u1, nil, "chain3/d1", doc, nil) {
		t.Error("chain3 get denied, want allow")
	}
	if !env.eval("get", u1, nil, "chain4/d1", doc, nil) {
		t.Error("chain4 get denied, want allow")
	}
	if !env.eval("get", u1, nil, "chain5/d1", doc, nil) {
		t.Error("chain5 get denied, want allow")
	}
	if !env.eval("create", u1, nil, "chain5/d2", nil, doc) {
		t.Error("chain5 create (exists) denied, want allow")
	}
	if env.eval("update", u1, nil, "chain5/d1", doc, doc) {
		t.Error("chain5 update (!exists when hop5 exists) allowed, want deny")
	}
	if !env.eval("delete", u1, nil, "chain5/d1", doc, nil) {
		t.Error("chain5 delete (fiveHopViaLet) denied, want allow")
	}

	// Flip hop4's next to s5Closed (ok=false) and to missing.
	env.docs["hop4/"+s4] = map[string]any{"next": s5Closed, "ok": true}
	if env.eval("get", u1, nil, "chain5/d1", doc, nil) {
		t.Error("chain5 get when hop5.ok==false allowed, want deny")
	}
	if env.eval("delete", u1, nil, "chain5/d1", doc, nil) {
		t.Error("chain5 delete (fiveHopViaLet) when hop5.ok==false allowed, want deny")
	}
	env.docs["hop4/"+s4] = map[string]any{"next": oMissing, "ok": true}
	if env.eval("create", u1, nil, "chain5/d2", nil, doc) {
		t.Error("chain5 create (exists missing hop5) allowed, want deny")
	}
	if !env.eval("update", u1, nil, "chain5/d1", doc, doc) {
		t.Error("chain5 update (!exists missing hop5) denied, want allow")
	}

	// Self-lookup on create.
	uNewOrg := nextDocRand("unew")
	env.docs[usersColl+"/"+uNewOrg] = map[string]any{"org": oNew}
	if !env.eval("create", uNewOrg, nil, orgsColl+"/"+oNew, nil, map[string]any{"open": true}) {
		t.Error("create org with !exists(self via user doc) denied, want allow")
	}
	if env.eval("create", u1, nil, orgsColl+"/"+oNew, nil, map[string]any{"open": true}) {
		t.Error("create org when user doc points to existing org allowed on !exists, want deny")
	}
	if env.eval("create", u1, nil, "self_mid/m1", nil, map[string]any{"org": oMissing}) {
		t.Error("create self_mid with !exists depending on uncreated self_mid allowed, want deny")
	}

	// Op.Read == nil must fail closed, even on !exists.
	if env.evalOp("delete", firestore.Op{Path: "two_fn_let/d1", Old: doc, UID: uMissOrg}) {
		t.Error("chained !exists with nil Op.Read allowed, want deny")
	}

	// 6-document chains (get, exists, !exists, via let/function) stay untranslated and reported.
	chain6 := base + "hop6/$(get(" + chain5 + ").data.next)"
	sixEnv := newNextDocEnv(t, true,
		`function sixHop() {`,
		`  let a = get(`+base+`hop1/$(request.auth.uid)).data.next;`,
		`  let b = get(`+base+`hop2/$(a)).data.next;`,
		`  let c = get(`+base+`hop3/$(b)).data.next;`,
		`  let d = get(`+base+`hop4/$(c)).data.next;`,
		`  let e = get(`+base+`hop5/$(d)).data.next;`,
		`  return get(`+base+`hop6/$(e));`,
		`}`,
		`match /ok5/{id} { allow get: if get(`+chain5+`).data.ok == true; }`,      // line 12
		`match /bad6_get/{id} { allow get: if get(`+chain6+`).data.ok == true; }`, // line 13
		`match /bad6_ex/{id} { allow get: if exists(`+chain6+`); }`,               // line 14
		`match /bad6_nex/{id} { allow get: if !exists(`+chain6+`); }`,             // line 15
		`match /bad6_fn/{id} { allow get: if sixHop().data.ok == true; }`,         // line 16
		`match /bad6_or/{id} { allow get: if get(`+chain6+`).data.ok == true || request.auth.uid == '`+admin+`'; }`, // line 17
	)
	if r := sixEnv.res.Report; r.Allows != 6 || r.Translated != 1 || r.Partial != 1 || r.Dropped != 4 {
		t.Fatalf("6-hop report = %d allows, %d translated, %d partial, %d dropped; want 6, 1, 1, 4\n%s",
			r.Allows, r.Translated, r.Partial, r.Dropped, r.Markdown())
	}
	reported := map[int]bool{}
	for _, iss := range sixEnv.res.Report.Issues {
		if iss.Severity == firestore.SevUntranslated {
			reported[iss.Line] = true
		}
	}
	for line := 13; line <= 17; line++ {
		if !reported[line] {
			t.Errorf("line %d: expected untranslated issue for 6-doc chain, issues: %+v", line, sixEnv.res.Report.Issues)
		}
	}
	if reported[12] {
		t.Errorf("line 12 (5-doc chain): unexpected untranslated issue: %+v", sixEnv.res.Report.Issues)
	}
	sixEnv.docs["hop1/"+u1] = map[string]any{"next": s2}
	sixEnv.docs["hop2/"+s2] = map[string]any{"next": s3}
	sixEnv.docs["hop3/"+s3] = map[string]any{"next": s4}
	sixEnv.docs["hop4/"+s4] = map[string]any{"next": s5}
	sixEnv.docs["hop5/"+s5] = map[string]any{"next": "s6", "ok": true}
	sixEnv.docs["hop6/s6"] = map[string]any{"ok": true}

	if !sixEnv.eval("get", u1, nil, "ok5/d1", doc, nil) {
		t.Error("ok5 beside 6-hop rules denied, want allow")
	}
	for _, coll := range []string{"bad6_get", "bad6_ex", "bad6_nex", "bad6_fn"} {
		if sixEnv.eval("get", u1, nil, coll+"/d1", doc, nil) {
			t.Errorf("%s (6-doc chain) allowed, want deny", coll)
		}
	}
	if !sixEnv.eval("get", admin, nil, "bad6_or/d1", doc, nil) {
		t.Error("bad6_or for admin (|| sibling) denied, want allow")
	}
	if sixEnv.eval("get", u1, nil, "bad6_or/d1", doc, nil) {
		t.Error("bad6_or for non-admin allowed, want deny")
	}
}

// TestNextDocChainedSemanticsAndSecurity tests Firestore's exact error vs
// missing behavior and cross-collection traversal isolation on chained lookups.
func TestNextDocChainedSemanticsAndSecurity(t *testing.T) {
	u1 := nextDocRand("u")
	admin := nextDocRand("adm")
	usersColl := nextDocRand("usr")
	midColl := nextDocRand("mid")
	orgsColl := nextDocRand("org")
	otherColl := nextDocRand("secret")
	oGood := nextDocRand("good")
	mGood := nextDocRand("mgood")
	subDoc := oGood + "/sub/deep"
	escapePath := "../" + otherColl + "/" + oGood

	base := "/databases/$(database)/documents/"
	userPath := base + usersColl + "/$(request.auth.uid)"

	p2Top := base + orgsColl + "/$(get(" + userPath + ").data.org)"
	p2Nest := base + orgsColl + "/$(get(" + userPath + ").data.meta.org)"
	p3 := base + orgsColl + "/$(get(" + base + midColl + "/$(get(" + userPath + ").data.mid)).data.org)"
	pMulti := base + orgsColl + "/$(get(" + userPath + ").data.org)/sub/$(get(" + userPath + ").data.sub)"

	forms := []struct{ name, expr string }{
		{"ex", "exists(P)"},
		{"nex", "!exists(P)"},
		{"data", "get(P).data.open == true"},
		{"ndata", "!(get(P).data.open == false)"},
		{"null", "get(P) == null"},
		{"nnull", "get(P) != null"},
		{"or", "!exists(P) || request.auth.uid == '" + admin + "'"},
	}

	var lines []string
	for _, s := range []struct{ prefix, path string }{
		{"top2", p2Top},
		{"nest2", p2Nest},
		{"hop3", p3},
	} {
		for _, f := range forms {
			lines = append(lines, fmt.Sprintf("match /%s_%s/{id} { allow get: if %s; }", s.prefix, f.name, strings.ReplaceAll(f.expr, "P", s.path)))
		}
	}
	lines = append(lines,
		"match /multi_err/{id} { allow get: if !exists("+pMulti+"); }",
		"match /mid_escape/{id} { allow get: if exists("+base+orgsColl+"/$(get("+userPath+").data.org)/members/$(request.auth.uid)); allow delete: if !exists("+base+orgsColl+"/$(get("+userPath+").data.org)/members/$(request.auth.uid)); }",
	)

	env := newNextDocEnv(t, false, lines...)
	openDoc := map[string]any{"open": true}
	env.docs[orgsColl+"/"+oGood] = openDoc
	env.docs[orgsColl+"/"+oGood+"/sub/ok"] = openDoc
	env.docs[orgsColl+"/"+oGood+"/members/"+u1] = openDoc
	// Decoys that must never be reached by /, .., ., or <nil>.
	for _, decoy := range []string{
		otherColl + "/" + oGood,
		otherColl + "/members/" + u1,
		"members/" + u1,
		orgsColl + "/" + subDoc,
		orgsColl + "/.",
		orgsColl + "/..",
		orgsColl + "/<nil>",
		orgsColl + "/a/b",
	} {
		env.docs[decoy] = openDoc
	}
	env.docs[midColl+"/"+mGood] = map[string]any{"org": oGood}

	// [ex, nex, data, ndata, null, nnull]
	there := []bool{true, false, true, true, false, true}
	absent := []bool{false, true, false, false, true, false}
	errored := []bool{false, false, false, false, false, false}

	check := func(label, prefix, uid string, want []bool, orForAdmin bool) {
		t.Helper()
		for i, f := range forms[:6] {
			if got := env.eval("get", uid, nil, prefix+"_"+f.name+"/d1", map[string]any{"v": 1}, nil); got != want[i] {
				t.Errorf("%s (%s %s): allowed=%v, want %v", label, prefix, f.name, got, want[i])
			}
		}
		if orForAdmin {
			if !env.eval("get", admin, nil, prefix+"_or/d1", map[string]any{"v": 1}, nil) {
				t.Errorf("%s (%s or for admin): denied, want allow", label, prefix)
			}
		}
	}

	// 1. top2: valid, missing intermediate doc, missing field, list/map (error), non-name/traversal (absent).
	env.docs[usersColl+"/"+u1] = map[string]any{"org": oGood}
	check("top2 valid", "top2", u1, there, false)

	// Final looked-up doc exists but lacks the read field: data and ndata both deny, exists is true.
	oNoField := nextDocRand("nofield")
	env.docs[orgsColl+"/"+oNoField] = map[string]any{"other": true}
	env.docs[usersColl+"/"+u1] = map[string]any{"org": oNoField}
	check("top2 missing field on final doc", "top2", u1, []bool{true, false, false, false, false, true}, false)

	delete(env.docs, usersColl+"/"+u1)
	delete(env.docs, usersColl+"/"+admin)
	check("top2 missing user doc", "top2", u1, errored, true)
	check("top2 guest", "top2", "", errored, false)

	env.docs[usersColl+"/"+u1] = map[string]any{"other": oGood}
	env.docs[usersColl+"/"+admin] = map[string]any{"other": oGood}
	check("top2 missing org field", "top2", u1, errored, true)

	for _, errVal := range []struct {
		label string
		val   any
	}{
		{"list", []any{oGood}},
		{"empty_list", []any{}},
		{"map", map[string]any{"id": oGood}},
		{"empty_map", map[string]any{}},
	} {
		env.docs[usersColl+"/"+u1] = map[string]any{"org": errVal.val}
		env.docs[usersColl+"/"+admin] = map[string]any{"org": errVal.val}
		check("top2 "+errVal.label, "top2", u1, errored, true)
	}

	// Bytes field in looked-up document (top-level and nested) is an error.
	env.docs[usersColl+"/"+u1] = map[string]any{"org": "Z29vZA=="}
	env.types[usersColl+"/"+u1] = map[string]string{"org": "bytes"}
	check("top2 bytes field", "top2", u1, errored, false)
	env.docs[usersColl+"/"+u1] = map[string]any{"meta": map[string]any{"org": "Z29vZA=="}}
	env.types[usersColl+"/"+u1] = map[string]string{"meta.org": "bytes"}
	check("nest2 bytes field", "nest2", u1, errored, false)
	delete(env.types, usersColl+"/"+u1)

	for _, bad := range []struct {
		label string
		val   any
	}{
		{"null", nil},
		{"int", 42},
		{"zero", 0},
		{"neg_int", -3},
		{"float", 7.5},
		{"bool_true", true},
		{"bool_false", false},
		{"empty", ""},
		{"dot", "."},
		{"dots", ".."},
		{"slash_sub", subDoc},
		{"slash_escape", escapePath},
		{"slash_ab", "a/b"},
		{"slash_lead", "/" + oGood},
		{"slash_trail", oGood + "/"},
		{"slash_only", "/"},
		{"missing_org", nextDocRand("nope")},
	} {
		env.docs[usersColl+"/"+u1] = map[string]any{"org": bad.val}
		check("top2 "+bad.label, "top2", u1, absent, false)
	}

	// 2. nest2: nested intermediate field errors (missing parent, non-map parent, list/map leaf) & absent values.
	env.docs[usersColl+"/"+u1] = map[string]any{"meta": map[string]any{"org": oGood}}
	check("nest2 valid", "nest2", u1, there, false)

	for _, badDoc := range []struct {
		label string
		doc   map[string]any
	}{
		{"missing_parent", map[string]any{}},
		{"missing_leaf", map[string]any{"meta": map[string]any{}}},
		{"parent_string", map[string]any{"meta": oGood}},
		{"parent_int", map[string]any{"meta": 7}},
		{"parent_null", map[string]any{"meta": nil}},
		{"parent_list", map[string]any{"meta": []any{oGood}}},
		{"leaf_list", map[string]any{"meta": map[string]any{"org": []any{oGood}}}},
		{"leaf_map", map[string]any{"meta": map[string]any{"org": map[string]any{"a": 1}}}},
	} {
		env.docs[usersColl+"/"+u1] = badDoc.doc
		env.docs[usersColl+"/"+admin] = badDoc.doc
		check("nest2 "+badDoc.label, "nest2", u1, errored, true)
	}
	for _, absVal := range []any{nil, 42, true, "", ".", "..", subDoc, escapePath} {
		env.docs[usersColl+"/"+u1] = map[string]any{"meta": map[string]any{"org": absVal}}
		check(fmt.Sprintf("nest2 absent %#v", absVal), "nest2", u1, absent, false)
	}

	// 3. hop3: step 1 invalid name (null/int/empty/slash) means step 2 doc is missing -> ERROR (even on !exists(step3))!
	env.docs[usersColl+"/"+u1] = map[string]any{"mid": mGood}
	check("hop3 valid", "hop3", u1, there, false)
	for _, badStep1 := range []any{nil, 42, true, "", ".", "..", "a/b", nextDocRand("nomid"), []any{mGood}, map[string]any{"x": 1}} {
		env.docs[usersColl+"/"+u1] = map[string]any{"mid": badStep1}
		env.docs[usersColl+"/"+admin] = map[string]any{"mid": badStep1}
		check(fmt.Sprintf("hop3 bad step1 %#v", badStep1), "hop3", u1, errored, true)
	}
	// Step 2 missing field / list / map -> error; step 2 null/int/empty/slash -> absent at final step3.
	env.docs[usersColl+"/"+u1] = map[string]any{"mid": mGood}
	env.docs[midColl+"/"+mGood] = map[string]any{}
	check("hop3 missing step2 field", "hop3", u1, errored, false)
	env.docs[midColl+"/"+mGood] = map[string]any{"org": []any{oGood}}
	check("hop3 list step2 field", "hop3", u1, errored, false)
	env.docs[midColl+"/"+mGood] = map[string]any{"org": escapePath}
	check("hop3 escape step2 field", "hop3", u1, absent, false)

	// 4. Multi-segment error precedence: missing/list segment + slash segment -> error wins -> !exists denies.
	env.docs[usersColl+"/"+u1] = map[string]any{"org": "a/b"}
	if env.eval("get", u1, nil, "multi_err/d1", map[string]any{}, nil) {
		t.Error("multi_err with slash org and missing sub allowed on !exists, want deny")
	}
	env.docs[usersColl+"/"+u1] = map[string]any{"org": []any{"x"}, "sub": "a/b"}
	if env.eval("get", u1, nil, "multi_err/d1", map[string]any{}, nil) {
		t.Error("multi_err with list org and slash sub allowed on !exists, want deny")
	}
	env.docs[usersColl+"/"+u1] = map[string]any{"org": "a/b", "sub": ""}
	if !env.eval("get", u1, nil, "multi_err/d1", map[string]any{}, nil) {
		t.Error("multi_err with both segments absent (slash and empty) denied on !exists, want allow")
	}

	// 5. Middle-segment traversal must never reach otherColl/members/u1 or members/u1.
	env.docs[usersColl+"/"+u1] = map[string]any{"org": oGood}
	if !env.eval("get", u1, nil, "mid_escape/d1", map[string]any{}, nil) {
		t.Error("mid_escape valid denied, want allow")
	}
	for _, esc := range []string{"../" + otherColl, "..", ".", "a/../../" + otherColl} {
		env.docs[usersColl+"/"+u1] = map[string]any{"org": esc}
		if env.eval("get", u1, nil, "mid_escape/d1", map[string]any{}, nil) {
			t.Errorf("mid_escape exists with %q reached another collection, want deny", esc)
		}
		if !env.eval("delete", u1, nil, "mid_escape/d1", map[string]any{}, nil) {
			t.Errorf("mid_escape !exists with %q denied, want allow", esc)
		}
	}

	// 6. Firestore writes numbers, booleans, and null out as document names
	// (42, 0, -3, 7.5, true, false, null). When a document of that name exists,
	// chained exists(), get(), get().data, and get() != null MUST find it.
	namedVals := []struct {
		name string
		val  any
	}{
		{"42", 42},
		{"42", float64(42)},
		{"0", 0},
		{"-3", -3},
		{"7.5", 7.5},
		{"true", true},
		{"false", false},
		{"null", nil},
	}
	for _, nv := range namedVals {
		env.docs[orgsColl+"/"+nv.name] = openDoc
		env.docs[midColl+"/"+nv.name] = map[string]any{"org": oGood}
	}
	for _, nv := range namedVals {
		env.docs[usersColl+"/"+u1] = map[string]any{"org": nv.val}
		check(fmt.Sprintf("top2 named doc %s (%T)", nv.name, nv.val), "top2", u1, there, false)

		env.docs[usersColl+"/"+u1] = map[string]any{"meta": map[string]any{"org": nv.val}}
		check(fmt.Sprintf("nest2 named doc %s (%T)", nv.name, nv.val), "nest2", u1, there, false)

		env.docs[usersColl+"/"+u1] = map[string]any{"mid": nv.val}
		check(fmt.Sprintf("hop3 named intermediate doc %s (%T)", nv.name, nv.val), "hop3", u1, there, false)
	}
}

// TestNextDocJoinedPaths tests put-together path segments in get() and exists()
// with up to 8 parts (literals, uid, claims, path wildcards, stored and new
// document fields, through functions and let bindings), 9-part reporting, and
// Firestore's non-text error vs empty/slash absent semantics.
func TestNextDocJoinedPaths(t *testing.T) {
	u1 := nextDocRand("u")
	admin := nextDocRand("adm")
	memColl := nextDocRand("mem")
	otherColl := nextDocRand("secret")
	teamGood := nextDocRand("team")
	teamMiss := nextDocRand("tmiss")
	orgGood := nextDocRand("org")

	base := "/databases/$(database)/documents/"
	join3 := "request.auth.uid + '_' + resource.data.team"
	join8 := "request.auth.uid + '_' + request.auth.token.org + '_' + id + '_' + resource.data.team + '_end'"
	join9 := join8 + " + '_extra'"

	env := newNextDocEnv(t, false,
		`function memberKey(team) { return request.auth.uid + '_' + team; }`,
		`function joinPair(a, b) { return a + b; }`,
		`function hasMemberViaLet() {`,
		`  let p = request.auth.uid + '_';`,
		`  let k = p + resource.data.team;`,
		`  return exists(`+base+memColl+`/$(k));`,
		`}`,
		`function memberPath() {`,
		`  let k = request.auth.uid + '_' + resource.data.team;`,
		`  return `+base+memColl+`/$(k);`,
		`}`,
		`match /j_res/{id} {`,
		`  allow get: if exists(`+base+memColl+`/$(`+join3+`));`,
		`  allow update: if get(`+base+memColl+`/$(`+join3+`)).data.role == 'editor';`,
		`  allow delete: if !exists(`+base+memColl+`/$(`+join3+`));`,
		`}`,
		`match /j_vals/{id} {`,
		`  allow get: if get(memberPath()).data.label.trim() == 'ok' && get(memberPath()).data.tags.size() == 2 && get(memberPath()).data.tags.toSet().size() == 2;`,
		`}`,
		`match /j_distinct/{id} {`,
		`  allow get: if exists(`+base+memColl+`/$(request.auth.uid + '_' + resource.data.a)) && !exists(`+base+memColl+`/$(request.auth.uid + '_' + resource.data.b));`,
		`}`,
		`match /j_res_and_req/{id} {`,
		`  allow update: if exists(`+base+memColl+`/$(resource.data.team + '_' + request.resource.data.team));`,
		`}`,
		`match /j_empty_lit/{id} {`,
		`  allow get: if exists(`+base+memColl+`/$('' + resource.data.a));`,
		`  allow delete: if !exists(`+base+memColl+`/$('' + resource.data.a));`,
		`}`,
		`match /j_claim_err/{id} {`,
		`  allow get: if exists(`+base+memColl+`/$(request.auth.token.org + '_' + id));`,
		`  allow delete: if !exists(`+base+memColl+`/$(request.auth.token.org + '_' + id));`,
		`}`,
		`match /j_res_null/{id} {`,
		`  allow get: if get(`+base+memColl+`/$(`+join3+`)) == null;`,
		`  allow update: if get(`+base+memColl+`/$(`+join3+`)) != null;`,
		`  allow delete: if !(get(`+base+memColl+`/$(`+join3+`)).data.locked == true);`,
		`}`,
		`match /j_res_or/{id} {`,
		`  allow get: if !exists(`+base+memColl+`/$(`+join3+`)) || request.auth.uid == '`+admin+`';`,
		`}`,
		`match /j_req/{id} {`,
		`  allow create: if exists(`+base+memColl+`/$(request.auth.uid + '_' + request.resource.data.team));`,
		`  allow update: if !exists(`+base+memColl+`/$(request.auth.uid + '_' + request.resource.data.meta.team));`,
		`}`,
		`match /j_sources/{org}/items/{id} {`,
		`  allow get: if exists(`+base+memColl+`/$(org + '_' + id + '_' + request.auth.token.tag));`,
		`  allow update: if exists(`+base+memColl+`/$(request.auth.token.job.id + '_' + resource.id + '_' + resource.data.meta.team));`,
		`  allow delete: if exists(`+base+memColl+`/$(request.auth.token['org-id'] + '_' + resource.data.team));`,
		`}`,
		`match /j_mid_multi/{id} {`,
		`  allow get: if exists(`+base+`orgs/$(request.auth.token.org + '_' + resource.data.team)/members/$(request.auth.uid + '_' + id));`,
		`}`,
		`match /j_fn_let/{id} {`,
		`  allow get: if hasMemberViaLet();`,
		`  allow update: if exists(`+base+memColl+`/$(memberKey(resource.data.team)));`,
		`  allow delete: if exists(`+base+memColl+`/$(joinPair(resource.data.a, resource.data.b)));`,
		`}`,
		`match /j_nolit/{id} {`,
		`  allow get: if exists(`+base+memColl+`/$(resource.data.a + resource.data.b));`,
		`  allow delete: if !exists(`+base+memColl+`/$(resource.data.a + resource.data.b));`,
		`}`,
		`match /j_lit_slash/{id} {`,
		`  allow get: if exists(`+base+memColl+`/$(resource.data.a + '/' + resource.data.b));`,
		`  allow delete: if !exists(`+base+memColl+`/$(resource.data.a + '/' + resource.data.b));`,
		`}`,
		`match /j_eight/{id} {`,
		`  allow get: if exists(`+base+memColl+`/$(`+join8+`));`,
		`  allow update: if exists(`+base+memColl+`/$((request.auth.uid + '_') + (request.auth.token.org + '_') + (id + '_') + (resource.data.team + '_end')));`,
		`}`,
		`match /`+memColl+`/{id} {`,
		`  allow create: if !exists(`+base+memColl+`/$(request.auth.uid + '_' + request.resource.data.team));`,
		`}`,
	)

	goodKey := u1 + "_" + teamGood
	env.docs[memColl+"/"+goodKey] = map[string]any{"role": "editor", "locked": false, "label": " ok ", "tags": []any{"x", "y"}}
	env.docs[memColl+"/"+teamGood+"_"+teamMiss] = map[string]any{"ok": true}
	env.docs[memColl+"/"+teamGood] = map[string]any{"ok": true}
	env.docs[memColl+"/"+orgGood+"_i1"] = map[string]any{"ok": true}
	env.docs[memColl+"/"+u1+"_my team"] = map[string]any{"role": "editor"}
	env.docs[memColl+"/"+orgGood+"_i1_tag1"] = map[string]any{"ok": true}
	env.docs[memColl+"/j1_i1_"+teamGood] = map[string]any{"ok": true}
	env.docs[memColl+"/"+orgGood+"_"+teamGood] = map[string]any{"ok": true}
	env.docs["orgs/"+orgGood+"_"+teamGood+"/members/"+u1+"_i1"] = map[string]any{"ok": true}
	env.docs[memColl+"/foobar"] = map[string]any{"ok": true}
	env.docs[memColl+"/"+u1+"_"+orgGood+"_i1_"+teamGood+"_end"] = map[string]any{"ok": true}
	// Decoys for slash / traversal isolation and non-text join rejection.
	env.docs[otherColl+"/secret"] = map[string]any{"role": "editor", "locked": false}
	env.docs[memColl+"/"+goodKey+"/sub/doc"] = map[string]any{"role": "editor", "locked": false}
	env.docs[memColl+"/foo/bar"] = map[string]any{"role": "editor", "locked": false}
	env.docs[memColl+"/."] = map[string]any{"role": "editor"}
	env.docs[memColl+"/.."] = map[string]any{"role": "editor"}
	env.docs[memColl+"/.a"] = map[string]any{"role": "editor"}
	env.docs[memColl+"/"+u1+"_"] = map[string]any{"role": "editor"}
	env.docs[memColl+"/"+u1+"_42"] = map[string]any{"role": "editor"}
	env.docs[memColl+"/"+u1+"_0"] = map[string]any{"role": "editor"}
	env.docs[memColl+"/"+u1+"_7.5"] = map[string]any{"role": "editor"}
	env.docs[memColl+"/"+u1+"_null"] = map[string]any{"role": "editor"}
	env.docs[memColl+"/"+u1+"_true"] = map[string]any{"role": "editor"}
	env.docs[memColl+"/"+u1+"_false"] = map[string]any{"role": "editor"}

	docGood := map[string]any{"team": teamGood, "meta": map[string]any{"team": teamGood}, "a": "foo", "b": "bar"}
	docMiss := map[string]any{"team": teamMiss}

	// Positive and missing-target cases.
	if !env.eval("get", u1, nil, "j_res/i1", docGood, nil) {
		t.Error("j_res get (existing joined key) denied, want allow")
	}
	if env.eval("get", u1, nil, "j_res/i1", docMiss, nil) {
		t.Error("j_res get (missing joined key) allowed, want deny")
	}
	if !env.eval("update", u1, nil, "j_res/i1", docGood, docGood) {
		t.Error("j_res update (get().data.role == 'editor') denied, want allow")
	}
	if env.eval("delete", u1, nil, "j_res/i1", docGood, nil) {
		t.Error("j_res delete (!exists existing) allowed, want deny")
	}
	if !env.eval("delete", u1, nil, "j_res/i1", docMiss, nil) {
		t.Error("j_res delete (!exists missing) denied, want allow")
	}
	if env.eval("get", u1, nil, "j_res_null/i1", docGood, nil) {
		t.Error("j_res_null (get == null on existing) allowed, want deny")
	}
	if !env.eval("get", u1, nil, "j_res_null/i1", docMiss, nil) {
		t.Error("j_res_null (get == null on missing) denied, want allow")
	}
	if !env.eval("update", u1, nil, "j_res_null/i1", docGood, docGood) {
		t.Error("j_res_null (get != null on existing) denied, want allow")
	}
	if !env.eval("delete", u1, nil, "j_res_null/i1", docGood, nil) {
		t.Error("j_res_null (!(locked == true) on unlocked) denied, want allow")
	}
	if env.eval("delete", u1, nil, "j_res_null/i1", docMiss, nil) {
		t.Error("j_res_null (!(locked == true) on missing doc) allowed, want deny")
	}

	// Spaces preserved literally.
	if !env.eval("get", u1, nil, "j_res/i1", map[string]any{"team": "my team"}, nil) {
		t.Error("j_res with space in team name denied, want allow")
	}
	if env.eval("get", u1, nil, "j_res/i1", map[string]any{"team": " " + teamGood + " "}, nil) {
		t.Error("j_res with padded team name allowed, want deny")
	}

	// Missing part (guest, missing field, missing doc) -> error -> denies even under !exists and get == null.
	for _, tc := range []struct {
		label string
		uid   string
		old   map[string]any
	}{
		{"guest", "", docGood},
		{"missing_field", u1, map[string]any{"other": teamGood}},
		{"missing_doc", u1, nil},
	} {
		if env.eval("get", tc.uid, nil, "j_res/i1", tc.old, nil) {
			t.Errorf("j_res %s exists allowed, want deny", tc.label)
		}
		if env.eval("delete", tc.uid, nil, "j_res/i1", tc.old, nil) {
			t.Errorf("j_res %s !exists allowed, want deny", tc.label)
		}
		if env.eval("get", tc.uid, nil, "j_res_null/i1", tc.old, nil) {
			t.Errorf("j_res %s get==null allowed, want deny", tc.label)
		}
		if tc.uid != "" {
			if !env.eval("get", admin, nil, "j_res_or/i1", tc.old, nil) {
				t.Errorf("j_res_or %s for admin denied, want allow", tc.label)
			}
		}
	}

	// Non-text part in a put-together path MUST be an error (NOT stringified!), denying even !exists and get == null.
	for _, bad := range []struct {
		label string
		val   any
	}{
		{"int", 42},
		{"zero", 0},
		{"float", 7.5},
		{"null", nil},
		{"bool_true", true},
		{"bool_false", false},
		{"list", []any{teamGood}},
		{"map", map[string]any{"id": teamGood}},
	} {
		d := map[string]any{"team": bad.val}
		if env.eval("get", u1, nil, "j_res/i1", d, nil) {
			t.Errorf("j_res non-text %s exists allowed, want deny", bad.label)
		}
		if env.eval("delete", u1, nil, "j_res/i1", d, nil) {
			t.Errorf("j_res non-text %s !exists allowed (must be error, not absent), want deny", bad.label)
		}
		if env.eval("get", u1, nil, "j_res_null/i1", d, nil) {
			t.Errorf("j_res non-text %s get==null allowed, want deny", bad.label)
		}
		if !env.eval("get", admin, nil, "j_res_or/i1", d, nil) {
			t.Errorf("j_res_or non-text %s for admin denied, want allow", bad.label)
		}
	}

	// Empty string part joined with non-empty text yields a valid non-empty name (e.g., u1 + "_" and "." + "a").
	if !env.eval("get", u1, nil, "j_res/i1", map[string]any{"team": ""}, nil) {
		t.Error("j_res with empty team (result u1_) denied, want allow")
	}
	if !env.eval("get", u1, nil, "j_nolit/i1", map[string]any{"a": ".", "b": "a"}, nil) {
		t.Error("j_nolit with '.' + 'a' (result .a) denied, want allow")
	}

	// Bytes field in put-together path is not a text -> error (stored and new doc).
	if env.evalOp("delete", firestore.Op{
		Path:     "j_res/i1",
		Old:      map[string]any{"team": "Z29vZA=="},
		OldTypes: map[string]string{"team": "bytes"},
		UID:      u1,
		Read:     func(p string) (map[string]any, error) { return env.docs[p], nil },
	}) {
		t.Error("j_res bytes field !exists allowed, want deny")
	}
	if env.evalOp("update", firestore.Op{
		Path:      "j_req/i1",
		Old:       docGood,
		Next:      map[string]any{"meta": map[string]any{"team": "Z29vZA=="}},
		NextTypes: map[string]string{"meta.team": "bytes"},
		UID:       u1,
		Read:      func(p string) (map[string]any, error) { return env.docs[p], nil },
	}) {
		t.Error("j_req bytes nested field !exists allowed, want deny")
	}
	// Missing/non-map parent of nested field in put-together path -> error (denies !exists).
	for _, badMeta := range []map[string]any{{}, {"meta": "not-a-map"}, {"meta": nil}, {"meta": 7}} {
		if env.eval("update", u1, nil, "j_req/i1", docGood, badMeta) {
			t.Errorf("j_req !exists with bad nested meta %#v allowed, want deny", badMeta)
		}
	}

	// Empty result, ".", "..", and result containing "/" -> nothing is there (exists=false, !exists=true, get==null true).
	for _, tc := range []struct {
		label string
		a, b  string
	}{
		{"empty_empty", "", ""},
		{"dot", ".", ""},
		{"dots", ".", "."},
		{"slash_in_b", "foo", "/bar"},
		{"slash_in_a", "foo/", "bar"},
		{"escape_other", "../" + otherColl + "/", "secret"},
	} {
		d := map[string]any{"a": tc.a, "b": tc.b}
		if env.eval("get", u1, nil, "j_nolit/i1", d, nil) {
			t.Errorf("j_nolit %s exists allowed, want deny", tc.label)
		}
		if !env.eval("delete", u1, nil, "j_nolit/i1", d, nil) {
			t.Errorf("j_nolit %s !exists denied, want allow", tc.label)
		}
	}
	// Slash in team field of uid + '_' + team must never reach subdoc or other collection.
	for _, slashTeam := range []string{teamGood + "/sub/doc", "../" + otherColl + "/secret", "a/b"} {
		d := map[string]any{"team": slashTeam}
		if env.eval("get", u1, nil, "j_res/i1", d, nil) {
			t.Errorf("j_res slash team %q exists allowed, want deny", slashTeam)
		}
		if !env.eval("delete", u1, nil, "j_res/i1", d, nil) {
			t.Errorf("j_res slash team %q !exists denied, want allow", slashTeam)
		}
		if !env.eval("get", u1, nil, "j_res_null/i1", d, nil) {
			t.Errorf("j_res slash team %q get==null denied, want allow", slashTeam)
		}
	}
	// Literal '/' inside a joined segment also means nothing is there.
	if env.eval("get", u1, nil, "j_lit_slash/i1", map[string]any{"a": "foo", "b": "bar"}, nil) {
		t.Error("j_lit_slash exists allowed, want deny")
	}
	if !env.eval("delete", u1, nil, "j_lit_slash/i1", map[string]any{"a": "foo", "b": "bar"}, nil) {
		t.Error("j_lit_slash !exists denied, want allow")
	}
	// Non-text in no-literal join (string + int) is an error.
	if env.eval("delete", u1, nil, "j_nolit/i1", map[string]any{"a": "foo", "b": 42}, nil) {
		t.Error("j_nolit string+int !exists allowed, want deny")
	}

	// request.resource.data (create/update), claims, nested claims, wildcards, resource.id, middle & multi segments.
	if !env.eval("create", u1, nil, "j_req/i1", nil, docGood) {
		t.Error("j_req create with request.resource.data.team denied, want allow")
	}
	if env.eval("create", u1, nil, "j_req/i1", nil, map[string]any{"team": 99}) {
		t.Error("j_req create with numeric team allowed, want deny")
	}
	if !env.eval("update", u1, nil, "j_req/i1", docGood, map[string]any{"meta": map[string]any{"team": teamMiss}}) {
		t.Error("j_req update (!exists nested request.resource.data.meta.team) denied, want allow")
	}
	if env.eval("update", u1, nil, "j_req/i1", docGood, map[string]any{"meta": map[string]any{"team": 42}}) {
		t.Error("j_req update (!exists numeric nested field) allowed, want deny")
	}
	tok := map[string]any{"tag": "tag1", "org": orgGood, "org-id": orgGood, "job": map[string]any{"id": "j1"}}
	if !env.eval("get", u1, tok, "j_sources/"+orgGood+"/items/i1", docGood, nil) {
		t.Error("j_sources get (wildcards + claim) denied, want allow")
	}
	if !env.eval("update", u1, tok, "j_sources/"+orgGood+"/items/i1", docGood, docGood) {
		t.Error("j_sources update (nested claim + resource.id + nested field) denied, want allow")
	}
	if !env.eval("delete", u1, tok, "j_sources/"+orgGood+"/items/i1", docGood, nil) {
		t.Error("j_sources delete (bracket claim + field) denied, want allow")
	}
	if !env.eval("get", u1, tok, "j_mid_multi/i1", docGood, nil) {
		t.Error("j_mid_multi get (joined middle and last segments) denied, want allow")
	}

	// Functions, let, path-returning helper + trim/size, stored+new in one join, empty literal, and claim errors.
	if !env.eval("get", u1, nil, "j_fn_let/i1", docGood, nil) {
		t.Error("j_fn_let get (hasMemberViaLet) denied, want allow")
	}
	if !env.eval("update", u1, nil, "j_fn_let/i1", docGood, docGood) {
		t.Error("j_fn_let update (memberKey) denied, want allow")
	}
	if !env.eval("delete", u1, nil, "j_fn_let/i1", docGood, nil) {
		t.Error("j_fn_let delete (joinPair) denied, want allow")
	}
	if !env.eval("get", u1, nil, "j_vals/i1", docGood, nil) {
		t.Error("j_vals get (memberPath + trim + size + toSet) denied, want allow")
	}
	if env.eval("get", u1, nil, "j_vals/i1", docMiss, nil) {
		t.Error("j_vals get (missing member) allowed, want deny")
	}
	// Distinct joined paths in one rule must not collide in lookup deduplication.
	if !env.eval("get", u1, nil, "j_distinct/i1", map[string]any{"a": teamGood, "b": teamMiss}, nil) {
		t.Error("j_distinct get (a exists, b missing) denied, want allow")
	}
	if env.eval("get", u1, nil, "j_distinct/i1", map[string]any{"a": teamGood, "b": teamGood}, nil) {
		t.Error("j_distinct get (both exist) allowed, want deny")
	}
	if env.eval("get", u1, nil, "j_distinct/i1", map[string]any{"a": teamMiss, "b": teamGood}, nil) {
		t.Error("j_distinct get (a missing, b exists) allowed, want deny")
	}
	if !env.eval("update", u1, nil, "j_res_and_req/i1", map[string]any{"team": teamGood}, map[string]any{"team": teamMiss}) {
		t.Error("j_res_and_req update (stored + new field) denied, want allow")
	}
	if env.eval("update", u1, nil, "j_res_and_req/i1", map[string]any{"team": teamMiss}, map[string]any{"team": teamGood}) {
		t.Error("j_res_and_req update (reversed stored/new) allowed, want deny")
	}
	if !env.eval("get", u1, nil, "j_empty_lit/i1", map[string]any{"a": teamGood}, nil) {
		t.Error("j_empty_lit get with valid string denied, want allow")
	}
	if !env.eval("delete", u1, nil, "j_empty_lit/i1", map[string]any{"a": ""}, nil) {
		t.Error("j_empty_lit !exists with empty result denied, want allow")
	}
	for _, bad := range []any{42, nil, true} {
		if env.eval("delete", u1, nil, "j_empty_lit/i1", map[string]any{"a": bad}, nil) {
			t.Errorf("j_empty_lit !exists with non-text %#v allowed, want deny", bad)
		}
	}
	if !env.eval("get", u1, map[string]any{"org": orgGood}, "j_claim_err/i1", docGood, nil) {
		t.Error("j_claim_err get with valid claim denied, want allow")
	}
	for _, tc := range []struct {
		label   string
		uid     string
		noToken bool
		tok     map[string]any
	}{
		{"guest", "", true, nil},
		{"no_token", u1, true, map[string]any{"org": orgGood}},
		{"missing_claim", u1, false, map[string]any{}},
		{"int_claim", u1, false, map[string]any{"org": 42}},
		{"null_claim", u1, false, map[string]any{"org": nil}},
		{"bool_claim", u1, false, map[string]any{"org": true}},
		{"list_claim", u1, false, map[string]any{"org": []any{orgGood}}},
		{"map_claim", u1, false, map[string]any{"org": map[string]any{"id": orgGood}}},
	} {
		if env.evalOp("delete", firestore.Op{
			Path:    "j_claim_err/i1",
			Old:     docGood,
			UID:     tc.uid,
			Token:   tc.tok,
			NoToken: tc.noToken,
			Read:    func(p string) (map[string]any, error) { return env.docs[p], nil },
		}) {
			t.Errorf("j_claim_err !exists with %s allowed, want deny", tc.label)
		}
	}
	for _, slashClaim := range []string{"../" + otherColl + "/secret", "a/b"} {
		if env.eval("get", u1, map[string]any{"org": slashClaim}, "j_claim_err/i1", docGood, nil) {
			t.Errorf("j_claim_err exists with %q allowed, want deny", slashClaim)
		}
		if !env.eval("delete", u1, map[string]any{"org": slashClaim}, "j_claim_err/i1", docGood, nil) {
			t.Errorf("j_claim_err !exists with %q denied, want allow", slashClaim)
		}
	}
	if !env.eval("get", u1, tok, "j_eight/i1", docGood, nil) {
		t.Error("j_eight get (8 parts) denied, want allow")
	}
	if !env.eval("update", u1, tok, "j_eight/i1", docGood, docGood) {
		t.Error("j_eight update (8 parts grouped) denied, want allow")
	}

	// Self-lookup on create with joined path.
	if !env.eval("create", u1, nil, memColl+"/"+u1+"_"+teamMiss, nil, map[string]any{"team": teamMiss}) {
		t.Error("create mem with !exists(self via joined path) denied, want allow")
	}
	if env.eval("create", u1, nil, memColl+"/"+u1+"_"+teamMiss, nil, map[string]any{"team": teamGood}) {
		t.Error("create mem when joined path points to existing doc allowed on !exists, want deny")
	}

	// 9 parts (direct, via parens, via let) and =** wildcard stay untranslated and reported.
	badEnv := newNextDocEnv(t, true,
		`function nineViaLet() { let a = request.auth.uid + '_' + request.auth.token.org + '_' + resource.data.team; return a + '_1' + '_2' + '_3' + '_4'; }`,
		`match /ok8/{id} { allow get: if exists(`+base+memColl+`/$(`+join8+`)); }`,                                                        // line 5
		`match /bad9_flat/{id} { allow get: if exists(`+base+memColl+`/$(`+join9+`)); }`,                                                  // line 6
		`match /bad9_neg/{id} { allow get: if !exists(`+base+memColl+`/$(`+join9+`)); }`,                                                  // line 7
		`match /bad9_let/{id} { allow get: if exists(`+base+memColl+`/$(nineViaLet())); }`,                                                // line 8
		`match /bad9_group/{id} { allow get: if exists(`+base+memColl+`/$(('a' + 'b' + 'c') + ('d' + 'e' + 'f') + ('g' + 'h' + 'i'))); }`, // line 9
		`match /bad_wild/{rest=**} { allow get: if exists(`+base+memColl+`/$(request.auth.uid + '_' + rest)); }`,                          // line 10
		`match /bad9_or/{id} { allow get: if exists(`+base+memColl+`/$(`+join9+`)) || request.auth.uid == '`+admin+`'; }`,                 // line 11
	)
	if r := badEnv.res.Report; r.Allows != 7 || r.Translated != 1 || r.Partial != 1 || r.Dropped != 5 {
		t.Fatalf("9-part report = %d allows, %d translated, %d partial, %d dropped; want 7, 1, 1, 5\n%s",
			r.Allows, r.Translated, r.Partial, r.Dropped, r.Markdown())
	}
	reported := map[int]bool{}
	for _, iss := range badEnv.res.Report.Issues {
		if iss.Severity == firestore.SevUntranslated {
			reported[iss.Line] = true
		}
	}
	for line := 6; line <= 11; line++ {
		if !reported[line] {
			t.Errorf("line %d: expected untranslated issue, issues: %+v", line, badEnv.res.Report.Issues)
		}
	}
	if reported[5] {
		t.Errorf("line 5 (8 parts): unexpected untranslated issue: %+v", badEnv.res.Report.Issues)
	}
	badEnv.docs[memColl+"/"+u1+"_"+orgGood+"_i1_"+teamGood+"_end"] = map[string]any{"ok": true}
	if !badEnv.eval("get", u1, tok, "ok8/i1", docGood, nil) {
		t.Error("ok8 beside 9-part rules denied, want allow")
	}
	for _, p := range []string{"bad9_flat/i1", "bad9_neg/i1", "bad9_let/i1", "bad9_group/i1", "bad_wild/i1"} {
		if badEnv.eval("get", u1, tok, p, docGood, nil) {
			t.Errorf("%s allowed, want deny", p)
		}
	}
	if !badEnv.eval("get", admin, tok, "bad9_or/i1", docGood, nil) {
		t.Error("bad9_or for admin denied, want allow")
	}
}

// TestNextDocGetAfterWithClaim tests getAfter() and existsAfter() with
// top-level, bracketed, and nested claims (directly, in middle segments, and
// via functions/let), before-vs-after separation, and Firestore error vs
// missing semantics.
func TestNextDocGetAfterWithClaim(t *testing.T) {
	u1 := nextDocRand("u")
	admin := nextDocRand("adm")
	orgsColl := nextDocRand("org")
	otherColl := nextDocRand("secret")
	oGood := nextDocRand("good")
	oMiss := nextDocRand("miss")
	jGood := nextDocRand("job")
	subDoc := oGood + "/sub/deep"
	escapePath := "../" + otherColl + "/" + oGood

	base := "/databases/$(database)/documents/"
	pTop := base + orgsColl + "/$(request.auth.token.org)"
	pBrk := base + orgsColl + "/$(request.auth.token['org-id'])"
	pNest2 := base + "jobs/$(request.auth.token.job.id)"
	pNest3 := base + "teams/$(request.auth.token.a.b.c)"
	pMid := base + orgsColl + "/$(request.auth.token.org)/members/$(request.auth.uid)"
	pMix := base + orgsColl + "/$(id)/members/$(request.auth.token.org)"

	env := newNextDocEnv(t, false,
		`function afterOrg() { let oid = request.auth.token.org; return getAfter(`+base+orgsColl+`/$(oid)); }`,
		`function hasAfterOrg(oid) { return existsAfter(`+base+orgsColl+`/$(oid)); }`,
		`match /a_ex/{id} { allow create: if existsAfter(`+pTop+`); }`,
		`match /a_nex/{id} { allow create: if !existsAfter(`+pTop+`); }`,
		`match /a_data/{id} { allow create: if getAfter(`+pTop+`).data.ready == true; }`,
		`match /a_ndata/{id} { allow create: if !(getAfter(`+pTop+`).data.locked == true); }`,
		`match /a_null/{id} { allow create: if getAfter(`+pTop+`) == null; }`,
		`match /a_nnull/{id} { allow create: if getAfter(`+pTop+`) != null; }`,
		`match /a_or/{id} { allow create: if !existsAfter(`+pTop+`) || request.auth.uid == '`+admin+`'; }`,
		`match /a_both/{id} { allow create: if !exists(`+pTop+`) && existsAfter(`+pTop+`) && getAfter(`+pTop+`).data.ready == true; }`,
		`match /a_change/{id} { allow update: if get(`+pTop+`).data.ready == false && getAfter(`+pTop+`).data.ready == true; }`,
		`match /a_brk/{id} { allow create: if getAfter(`+pBrk+`).data.ready == true; }`,
		`match /a_nest2/{id} { allow create: if getAfter(`+pNest2+`).data.ready == true; allow delete: if !existsAfter(`+pNest2+`); }`,
		`match /a_nest3/{id} { allow create: if existsAfter(`+pNest3+`); allow delete: if !existsAfter(`+pNest3+`); }`,
		`match /a_mid/{id} { allow create: if existsAfter(`+pMid+`); allow delete: if !existsAfter(`+pMid+`); }`,
		`match /a_mix/{id} { allow create: if existsAfter(`+pMix+`); }`,
		`match /a_fn/{id} { allow create: if afterOrg().data.ready == true; allow update: if hasAfterOrg(request.auth.token.org); }`,
		`match /a_rich/{id} { allow create: if getAfter(`+pTop+`).data.meta.tier >= 2 && request.auth.uid in getAfter(`+pTop+`).data.members; }`,
		`match /a_two/{id} { allow create: if existsAfter(`+base+orgsColl+`/$(request.auth.token.orgA)) && !existsAfter(`+base+orgsColl+`/$(request.auth.token.orgB)); }`,
		`match /`+orgsColl+`/{id} { allow create: if getAfter(`+pTop+`).data.ready == true; }`,
	)

	if !env.m.UsesAfter() {
		t.Fatal("Manifest.UsesAfter() = false, want true")
	}

	ready := map[string]any{"ready": true, "locked": false, "meta": map[string]any{"tier": 3}, "members": []any{u1}}
	notReady := map[string]any{"ready": false, "locked": true, "meta": map[string]any{"tier": 1}, "members": []any{}}
	item := map[string]any{"v": 1}

	// Stored decoys and after decoys for traversal checks.
	for _, decoy := range []string{
		otherColl + "/" + oGood,
		otherColl + "/members/" + u1,
		"members/" + u1,
		orgsColl + "/" + subDoc,
		orgsColl + "/.",
		orgsColl + "/..",
		orgsColl + "/<nil>",
	} {
		env.docs[decoy] = ready
	}

	// 1. Created in batch (not stored before): existsAfter true, !exists && existsAfter true.
	afterCreated := map[string]map[string]any{
		orgsColl + "/" + oGood:                    ready,
		orgsColl + "/" + oGood + "/members/" + u1: ready,
		orgsColl + "/i1/members/" + oGood:         ready,
		"jobs/" + jGood:                           ready,
		"teams/" + oGood:                          ready,
		otherColl + "/" + oGood:                   ready,
		orgsColl + "/" + subDoc:                   ready,
	}
	tokGood := map[string]any{
		"org":    oGood,
		"org-id": oGood,
		"job":    map[string]any{"id": jGood},
		"a":      map[string]any{"b": map[string]any{"c": oGood}},
	}

	if !env.evalAfter("create", u1, tokGood, "a_ex/i1", nil, item, afterCreated) {
		t.Error("a_ex with created doc in After denied, want allow")
	}
	if env.evalAfter("create", u1, tokGood, "a_nex/i1", nil, item, afterCreated) {
		t.Error("a_nex with created doc in After allowed, want deny")
	}
	if !env.evalAfter("create", u1, tokGood, "a_data/i1", nil, item, afterCreated) {
		t.Error("a_data with ready doc in After denied, want allow")
	}
	if !env.evalAfter("create", u1, tokGood, "a_ndata/i1", nil, item, afterCreated) {
		t.Error("a_ndata with unlocked doc in After denied, want allow")
	}
	if env.evalAfter("create", u1, tokGood, "a_null/i1", nil, item, afterCreated) {
		t.Error("a_null with created doc in After allowed, want deny")
	}
	if !env.evalAfter("create", u1, tokGood, "a_nnull/i1", nil, item, afterCreated) {
		t.Error("a_nnull with created doc in After denied, want allow")
	}
	if !env.evalAfter("create", u1, tokGood, "a_both/i1", nil, item, afterCreated) {
		t.Error("a_both (!exists && existsAfter && ready) denied, want allow")
	}
	if !env.evalAfter("create", u1, tokGood, "a_brk/i1", nil, item, afterCreated) {
		t.Error("a_brk (bracketed claim) denied, want allow")
	}
	if !env.evalAfter("create", u1, tokGood, "a_nest2/i1", nil, item, afterCreated) {
		t.Error("a_nest2 (2-level claim) denied, want allow")
	}
	if !env.evalAfter("create", u1, tokGood, "a_nest3/i1", nil, item, afterCreated) {
		t.Error("a_nest3 (3-level claim) denied, want allow")
	}
	if !env.evalAfter("create", u1, tokGood, "a_mid/i1", nil, item, afterCreated) {
		t.Error("a_mid (claim in middle segment) denied, want allow")
	}
	if !env.evalAfter("create", u1, tokGood, "a_mix/i1", nil, item, afterCreated) {
		t.Error("a_mix (wildcard + claim) denied, want allow")
	}
	if !env.evalAfter("create", u1, tokGood, "a_fn/i1", nil, item, afterCreated) {
		t.Error("a_fn create (afterOrg via let) denied, want allow")
	}
	if !env.evalAfter("update", u1, tokGood, "a_fn/i1", item, item, afterCreated) {
		t.Error("a_fn update (hasAfterOrg) denied, want allow")
	}
	if !env.evalAfter("create", u1, tokGood, "a_rich/i1", nil, item, afterCreated) {
		t.Error("a_rich (nested field + list membership in getAfter) denied, want allow")
	}
	if !env.evalAfter("create", u1, map[string]any{"orgA": oGood, "orgB": oMiss}, "a_two/i1", nil, item, afterCreated) {
		t.Error("a_two (two distinct claims in existsAfter) denied, want allow")
	}
	if env.evalAfter("create", u1, map[string]any{"orgA": oGood, "orgB": oGood}, "a_two/i1", nil, item, afterCreated) {
		t.Error("a_two (both claims existing) allowed, want deny")
	}
	// Self-getAfter on a single write (no After map needed: uses op.Next).
	if !env.evalAfter("create", u1, tokGood, orgsColl+"/"+oGood, nil, ready, nil) {
		t.Error("self getAfter via claim (ready=true) denied, want allow")
	}
	if env.evalAfter("create", u1, tokGood, orgsColl+"/"+oGood, nil, notReady, nil) {
		t.Error("self getAfter via claim (ready=false) allowed, want deny")
	}
	// Middle-segment traversal in existsAfter must not reach otherColl/members/u1 or members/u1.
	for _, esc := range []string{"../" + otherColl, "..", "."} {
		if env.evalAfter("create", u1, map[string]any{"org": esc}, "a_mid/i1", nil, item, afterCreated) {
			t.Errorf("a_mid existsAfter with %q reached another collection, want deny", esc)
		}
		if !env.evalAfter("delete", u1, map[string]any{"org": esc}, "a_mid/i1", item, nil, afterCreated) {
			t.Errorf("a_mid !existsAfter with %q denied, want allow", esc)
		}
	}

	// 2. Stored doc updated in batch: get() sees old (ready=false), getAfter() sees new (ready=true).
	env.docs[orgsColl+"/"+oGood] = notReady
	if env.evalAfter("create", u1, tokGood, "a_both/i1", nil, item, afterCreated) {
		t.Error("a_both when doc already existed before allowed, want deny")
	}
	if !env.evalAfter("update", u1, tokGood, "a_change/i1", item, item, afterCreated) {
		t.Error("a_change (before false, after true) denied, want allow")
	}
	if env.evalAfter("update", u1, tokGood, "a_change/i1", item, item, map[string]map[string]any{}) {
		t.Error("a_change when not updated in After allowed, want deny")
	}

	// 3. Stored doc deleted in batch (After[path] == nil): existsAfter=false, !existsAfter=true, getAfter==null true.
	afterDeleted := map[string]map[string]any{orgsColl + "/" + oGood: nil}
	if env.evalAfter("create", u1, tokGood, "a_ex/i1", nil, item, afterDeleted) {
		t.Error("a_ex when deleted in After allowed, want deny")
	}
	if !env.evalAfter("create", u1, tokGood, "a_nex/i1", nil, item, afterDeleted) {
		t.Error("a_nex when deleted in After denied, want allow")
	}
	if !env.evalAfter("create", u1, tokGood, "a_null/i1", nil, item, afterDeleted) {
		t.Error("a_null when deleted in After denied, want allow")
	}
	if env.evalAfter("create", u1, tokGood, "a_nnull/i1", nil, item, afterDeleted) {
		t.Error("a_nnull when deleted in After allowed, want deny")
	}
	if env.evalAfter("create", u1, tokGood, "a_data/i1", nil, item, afterDeleted) {
		t.Error("a_data when deleted in After allowed, want deny")
	}
	if env.evalAfter("create", u1, tokGood, "a_ndata/i1", nil, item, afterDeleted) {
		t.Error("a_ndata when deleted in After allowed, want deny")
	}

	// 4. Unwritten doc falls back to Op.Read: stored doc exists -> existsAfter=true; missing doc -> existsAfter=false.
	env.docs[orgsColl+"/"+oGood] = ready
	if !env.evalAfter("create", u1, tokGood, "a_data/i1", nil, item, nil) {
		t.Error("a_data unwritten existing stored doc denied, want allow")
	}
	if !env.evalAfter("create", u1, map[string]any{"org": oMiss}, "a_nex/i1", nil, item, nil) {
		t.Error("a_nex unwritten missing doc denied, want allow")
	}
	// Op.Read == nil for an unwritten doc must fail closed, even on !existsAfter.
	if env.evalOp("create", firestore.Op{Path: "a_nex/i1", Next: item, UID: u1, Token: map[string]any{"org": oMiss}}) {
		t.Error("a_nex unwritten doc with nil Op.Read allowed, want deny")
	}

	// 5. Missing claim, guest, NoToken, list/map claim -> ERROR -> ALL deny (including !existsAfter & getAfter == null).
	errTokens := []struct {
		label   string
		uid     string
		noToken bool
		tok     map[string]any
	}{
		{"guest", "", true, nil},
		{"missing_claim", u1, false, map[string]any{"other": oGood}},
		{"nil_token", u1, false, nil},
		{"no_token_flag", u1, true, tokGood},
		{"list_claim", u1, false, map[string]any{"org": []any{oGood}}},
		{"map_claim", u1, false, map[string]any{"org": map[string]any{"id": oGood}}},
	}
	for _, tc := range errTokens {
		for _, coll := range []string{"a_ex", "a_nex", "a_data", "a_ndata", "a_null", "a_nnull"} {
			if env.evalOp("create", firestore.Op{
				Path:    coll + "/i1",
				Next:    item,
				UID:     tc.uid,
				Token:   tc.tok,
				NoToken: tc.noToken,
				After:   afterCreated,
				Read:    func(p string) (map[string]any, error) { return env.docs[p], nil },
			}) {
				t.Errorf("%s with %s allowed, want deny", coll, tc.label)
			}
		}
		if tc.uid != "" {
			if !env.evalOp("create", firestore.Op{
				Path:    "a_or/i1",
				Next:    item,
				UID:     admin,
				Token:   tc.tok,
				NoToken: tc.noToken,
				After:   afterCreated,
				Read:    func(p string) (map[string]any, error) { return env.docs[p], nil },
			}) {
				t.Errorf("a_or with %s for admin denied, want allow", tc.label)
			}
		}
	}
	// Nested claim missing parent / non-map parent -> error -> !existsAfter denies.
	for _, badNest := range []map[string]any{
		{},
		{"job": map[string]any{}},
		{"job": "str"},
		{"job": nil},
		{"job": []any{"x"}},
	} {
		if env.evalAfter("delete", u1, badNest, "a_nest2/i1", item, nil, afterCreated) {
			t.Errorf("a_nest2 !existsAfter with bad nested claim %#v allowed, want deny", badNest)
		}
	}

	// 6. When no document named 42/0/-3/7.5/true/false/null exists, and for
	// empty/./../slash/escape claims, nothing is there (absent).
	for _, bad := range []struct {
		label string
		val   any
	}{
		{"null", nil},
		{"int", 42},
		{"zero", 0},
		{"neg_int", -3},
		{"float", 7.5},
		{"bool_true", true},
		{"bool_false", false},
		{"empty", ""},
		{"dot", "."},
		{"dots", ".."},
		{"slash_sub", subDoc},
		{"slash_escape", escapePath},
		{"slash_only", "/"},
	} {
		tok := map[string]any{"org": bad.val}
		if env.evalAfter("create", u1, tok, "a_ex/i1", nil, item, afterCreated) {
			t.Errorf("a_ex with %s allowed, want deny", bad.label)
		}
		if !env.evalAfter("create", u1, tok, "a_nex/i1", nil, item, afterCreated) {
			t.Errorf("a_nex with %s denied, want allow", bad.label)
		}
		if !env.evalAfter("create", u1, tok, "a_null/i1", nil, item, afterCreated) {
			t.Errorf("a_null with %s denied, want allow", bad.label)
		}
		if env.evalAfter("create", u1, tok, "a_nnull/i1", nil, item, afterCreated) {
			t.Errorf("a_nnull with %s allowed, want deny", bad.label)
		}
		if env.evalAfter("create", u1, tok, "a_data/i1", nil, item, afterCreated) {
			t.Errorf("a_data with %s allowed, want deny", bad.label)
		}
		if env.evalAfter("create", u1, tok, "a_ndata/i1", nil, item, afterCreated) {
			t.Errorf("a_ndata with %s allowed, want deny", bad.label)
		}
	}

	// 7. Firestore writes numbers, booleans, and null in a claim path out as
	// document names (42, 0, -3, 7.5, true, false, null). When a document of
	// that name exists in After (or stored), existsAfter() and getAfter() MUST find it.
	namedVals := []struct {
		name string
		val  any
	}{
		{"42", 42},
		{"42", float64(42)},
		{"0", 0},
		{"-3", -3},
		{"7.5", 7.5},
		{"true", true},
		{"false", false},
		{"null", nil},
	}
	afterNamed := map[string]map[string]any{}
	for _, nv := range namedVals {
		afterNamed[orgsColl+"/"+nv.name] = ready
		afterNamed["jobs/"+nv.name] = ready
	}
	for _, nv := range namedVals {
		tok := map[string]any{"org": nv.val, "job": map[string]any{"id": nv.val}}
		if !env.evalAfter("create", u1, tok, "a_ex/i1", nil, item, afterNamed) {
			t.Errorf("a_ex with named after doc %s (%T) denied, want allow", nv.name, nv.val)
		}
		if env.evalAfter("create", u1, tok, "a_nex/i1", nil, item, afterNamed) {
			t.Errorf("a_nex with named after doc %s (%T) allowed, want deny", nv.name, nv.val)
		}
		if !env.evalAfter("create", u1, tok, "a_data/i1", nil, item, afterNamed) {
			t.Errorf("a_data with named after doc %s (%T) denied, want allow", nv.name, nv.val)
		}
		if !env.evalAfter("create", u1, tok, "a_ndata/i1", nil, item, afterNamed) {
			t.Errorf("a_ndata with named after doc %s (%T) denied, want allow", nv.name, nv.val)
		}
		if env.evalAfter("create", u1, tok, "a_null/i1", nil, item, afterNamed) {
			t.Errorf("a_null with named after doc %s (%T) allowed, want deny", nv.name, nv.val)
		}
		if !env.evalAfter("create", u1, tok, "a_nnull/i1", nil, item, afterNamed) {
			t.Errorf("a_nnull with named after doc %s (%T) denied, want allow", nv.name, nv.val)
		}
		if !env.evalAfter("create", u1, tok, "a_nest2/i1", nil, item, afterNamed) {
			t.Errorf("a_nest2 create with named after doc %s (%T) denied, want allow", nv.name, nv.val)
		}
		if env.evalAfter("delete", u1, tok, "a_nest2/i1", item, nil, afterNamed) {
			t.Errorf("a_nest2 !existsAfter with named after doc %s (%T) allowed, want deny", nv.name, nv.val)
		}
	}
	// Stored fallback and batch deletion for a numeric-named doc.
	env.docs[orgsColl+"/42"] = ready
	if !env.evalAfter("create", u1, map[string]any{"org": 42}, "a_data/i1", nil, item, nil) {
		t.Error("a_data with stored orgs/42 denied, want allow")
	}
	if env.evalAfter("create", u1, map[string]any{"org": 42}, "a_nex/i1", nil, item, nil) {
		t.Error("a_nex with stored orgs/42 allowed, want deny")
	}
	if !env.evalAfter("create", u1, map[string]any{"org": 42}, "a_nex/i1", nil, item, map[string]map[string]any{orgsColl + "/42": nil}) {
		t.Error("a_nex with orgs/42 deleted in batch denied, want allow")
	}
}

// TestNextDocListPlanning verifies that list query planning resolves
// document-independent chained and joined lookups accurately, and never widens
// document-dependent chained or joined lookups (including !exists).
func TestNextDocListPlanning(t *testing.T) {
	u1 := nextDocRand("u")
	u2 := nextDocRand("u")
	uMiss := nextDocRand("umiss")
	oOpen := nextDocRand("open")
	oClosed := nextDocRand("closed")
	tmGood := nextDocRand("tm")
	tmMiss := nextDocRand("tmmiss")

	base := "/databases/$(database)/documents/"
	env := newNextDocEnv(t, false,
		// Document-independent chained lookup.
		`match /chain_indep/{id} { allow list: if get(`+base+`orgs/$(get(`+base+`users/$(request.auth.uid)).data.org)).data.open == true; }`,
		`match /chain_indep_cond/{id} { allow list: if get(`+base+`orgs/$(get(`+base+`users/$(request.auth.uid)).data.org)).data.open == true && resource.data.public == true; }`,
		`match /chain_indep_nex/{id} { allow list: if !exists(`+base+`orgs/$(get(`+base+`users/$(request.auth.uid)).data.org)); }`,
		// Document-dependent chained lookup (resource field, doc id, 3-hop, and OR with doc field).
		`match /chain_dep_field/{id} { allow list: if get(`+base+`orgs/$(get(`+base+`users/$(resource.data.owner)).data.org)).data.open == true; }`,
		`match /chain_dep_nex/{id} { allow list: if !exists(`+base+`orgs/$(get(`+base+`users/$(resource.data.owner)).data.org)); }`,
		`match /chain_dep_id/{id} { allow list: if !exists(`+base+`orgs/$(get(`+base+`users/$(id)).data.org)); }`,
		`match /chain_dep_3hop/{id} { allow list: if get(`+base+`hop3/$(get(`+base+`hop2/$(get(`+base+`hop1/$(resource.data.owner)).data.next)).data.next)).data.ok == true; }`,
		`match /chain_dep_or/{id} { allow list: if resource.data.public == true || get(`+base+`orgs/$(get(`+base+`users/$(resource.data.owner)).data.org)).data.open == true; }`,
		`match /chain_dep_nex_or/{id} { allow list: if resource.data.public == true || !exists(`+base+`orgs/$(get(`+base+`users/$(resource.data.owner)).data.org)); }`,
		// Document-independent joined lookup.
		`match /join_indep/{id} { allow list: if exists(`+base+`members/$(request.auth.uid + '_' + request.auth.token.team)); }`,
		`match /join_indep_nex/{id} { allow list: if !exists(`+base+`members/$(request.auth.uid + '_' + request.auth.token.team)); }`,
		`match /join_indep_cond/{id} { allow list: if exists(`+base+`members/$(request.auth.uid + '_' + request.auth.token.team)) && resource.data.public == true; }`,
		// Document-dependent joined lookup (resource field, doc id, and OR with doc field).
		`match /join_dep_field/{id} { allow list: if exists(`+base+`members/$(request.auth.uid + '_' + resource.data.team)); }`,
		`match /join_dep_nex/{id} { allow list: if !exists(`+base+`members/$(request.auth.uid + '_' + resource.data.team)); }`,
		`match /join_dep_id/{id} { allow list: if !exists(`+base+`members/$(request.auth.uid + '_' + id)); }`,
		`match /join_dep_or/{id} { allow list: if resource.data.public == true || !exists(`+base+`members/$(request.auth.uid + '_' + resource.data.team)); }`,
	)

	env.docs["users/"+u1] = map[string]any{"org": oOpen}
	env.docs["users/"+u2] = map[string]any{"org": oClosed}
	env.docs["users/"+uMiss] = map[string]any{"org": nextDocRand("no")}
	env.docs["orgs/"+oOpen] = map[string]any{"open": true}
	env.docs["orgs/"+oClosed] = map[string]any{"open": false}
	env.docs["members/"+u1+"_"+tmGood] = map[string]any{"ok": true}

	// Document-independent chained plans.
	if p := env.plan("chain_indep", u1, nil); p.Outcome != rules.PlanAllowAll {
		t.Errorf("plan chain_indep (open org) = %s, want allow", p.Outcome)
	}
	if p := env.plan("chain_indep", u2, nil); p.Outcome != rules.PlanDenyAll {
		t.Errorf("plan chain_indep (closed org) = %s, want deny", p.Outcome)
	}
	if p := env.plan("chain_indep", "", nil); p.Outcome != rules.PlanDenyAll {
		t.Errorf("plan chain_indep (guest) = %s, want deny", p.Outcome)
	}
	if p := env.plan("chain_indep_cond", u1, nil); p.Outcome != rules.PlanConditional {
		t.Errorf("plan chain_indep_cond (open org) = %s, want conditional", p.Outcome)
	}
	if p := env.plan("chain_indep_cond", u2, nil); p.Outcome != rules.PlanDenyAll {
		t.Errorf("plan chain_indep_cond (closed org) = %s, want deny", p.Outcome)
	}
	if p := env.plan("chain_indep_nex", u1, nil); p.Outcome != rules.PlanDenyAll {
		t.Errorf("plan chain_indep_nex (existing org) = %s, want deny", p.Outcome)
	}
	if p := env.plan("chain_indep_nex", uMiss, nil); p.Outcome != rules.PlanAllowAll {
		t.Errorf("plan chain_indep_nex (missing org) = %s, want allow", p.Outcome)
	}
	if p := env.plan("chain_indep_nex", nextDocRand("nouser"), nil); p.Outcome != rules.PlanDenyAll {
		t.Errorf("plan chain_indep_nex (missing user doc) = %s, want deny", p.Outcome)
	}

	// Numeric/bool/null named org in document-independent chained list plan.
	uNum := nextDocRand("unum")
	env.docs["users/"+uNum] = map[string]any{"org": 42}
	if p := env.plan("chain_indep", uNum, nil); p.Outcome != rules.PlanDenyAll {
		t.Errorf("plan chain_indep (missing orgs/42) = %s, want deny", p.Outcome)
	}
	if p := env.plan("chain_indep_nex", uNum, nil); p.Outcome != rules.PlanAllowAll {
		t.Errorf("plan chain_indep_nex (missing orgs/42) = %s, want allow", p.Outcome)
	}
	env.docs["orgs/42"] = map[string]any{"open": true}
	if p := env.plan("chain_indep", uNum, nil); p.Outcome != rules.PlanAllowAll {
		t.Errorf("plan chain_indep (existing open orgs/42) = %s, want allow", p.Outcome)
	}
	if p := env.plan("chain_indep_nex", uNum, nil); p.Outcome != rules.PlanDenyAll {
		t.Errorf("plan chain_indep_nex (existing orgs/42) = %s, want deny", p.Outcome)
	}

	// Document-independent joined plans.
	if p := env.plan("join_indep", u1, map[string]any{"team": tmGood}); p.Outcome != rules.PlanAllowAll {
		t.Errorf("plan join_indep (member) = %s, want allow", p.Outcome)
	}
	if p := env.plan("join_indep", u1, map[string]any{"team": tmMiss}); p.Outcome != rules.PlanDenyAll {
		t.Errorf("plan join_indep (non-member) = %s, want deny", p.Outcome)
	}
	if p := env.plan("join_indep_cond", u1, map[string]any{"team": tmGood}); p.Outcome != rules.PlanConditional {
		t.Errorf("plan join_indep_cond (member) = %s, want conditional", p.Outcome)
	}
	if p := env.plan("join_indep_nex", u1, map[string]any{"team": tmMiss}); p.Outcome != rules.PlanAllowAll {
		t.Errorf("plan join_indep_nex (non-member) = %s, want allow", p.Outcome)
	}
	if p := env.plan("join_indep_nex", u1, map[string]any{"team": 42}); p.Outcome != rules.PlanDenyAll {
		t.Errorf("plan join_indep_nex (numeric claim) = %s, want deny", p.Outcome)
	}
	if p := env.plan("join_indep_nex", u1, map[string]any{}); p.Outcome != rules.PlanDenyAll {
		t.Errorf("plan join_indep_nex (missing claim) = %s, want deny", p.Outcome)
	}
	if p := env.plan("join_indep_nex", u1, map[string]any{"team": "a/b"}); p.Outcome != rules.PlanAllowAll {
		t.Errorf("plan join_indep_nex (slash in claim) = %s, want allow", p.Outcome)
	}

	// Document-dependent chained and joined plans MUST NEVER return PlanAllowAll,
	// MUST keep the dependent lookup as an unknown permit residual (len(Permits) > 0
	// with Filter == nil, not collapsed to static false with zero permits), and
	// MUST NOT collapse an OR branch into an un-narrowed filter.
	for _, coll := range []string{"chain_dep_field", "chain_dep_nex", "chain_dep_id", "chain_dep_3hop", "join_dep_field", "join_dep_nex", "join_dep_id"} {
		p := env.plan(coll, u1, nil)
		if p.Outcome == rules.PlanAllowAll {
			t.Errorf("plan %s = allow, must not widen document-dependent lookup", coll)
		}
		if len(p.AllowedBy) > 0 {
			t.Errorf("plan %s has unconditional AllowedBy=%v", coll, p.AllowedBy)
		}
		if len(p.Permits) == 0 {
			t.Errorf("plan %s has 0 permit residuals (outcome=%s), planner collapsed document-dependent lookup to false", coll, p.Outcome)
		}
		for _, r := range p.Permits {
			if r.Filter != nil {
				t.Errorf("plan %s produced concrete filter %+v for document-dependent lookup, want untranslatable residual", coll, r.Filter)
			}
		}
	}
	for _, coll := range []string{"chain_dep_or", "chain_dep_nex_or", "join_dep_or"} {
		p := env.plan(coll, u1, nil)
		if p.Outcome != rules.PlanConditional {
			t.Errorf("plan %s = %s, want conditional", coll, p.Outcome)
		}
		if len(p.AllowedBy) > 0 {
			t.Errorf("plan %s has unconditional AllowedBy=%v", coll, p.AllowedBy)
		}
		if len(p.Permits) == 1 && p.Permits[0].Filter != nil && p.Permits[0].Narrowed == "" {
			t.Errorf("plan %s collapsed chained lookup away into un-narrowed filter %+v", coll, p.Permits[0].Filter)
		}
	}
}
