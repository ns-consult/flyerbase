package dataapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/query"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

const serverRulesSrc = `rules_version = '2';
service cloud.firestore {
  match /databases/{database}/documents {
    match /posts/{id} {
      allow get, list: if request.auth != null && resource.data.owner == request.auth.uid;
      allow create: if request.auth != null && request.resource.data.owner == request.auth.uid;
      allow update, delete: if request.auth != null && resource.data.owner == request.auth.uid;
    }
  }
}
`

func serverRand(prefix string) string {
	return prefix + strconv.Itoa(1000+rand.IntN(900000))
}

type serverFixture struct {
	t   *testing.T
	api *API
	eng *rules.Engine
	m   *firestore.Manifest
	dir string
}

func newServerFixture(t *testing.T, allowWorkloads bool, legacyManifest bool) *serverFixture {
	t.Helper()
	_, js := testenv.NATS(t)
	l := &commitlog.Log{JS: js, Scope: scope}
	if err := l.Ensure(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	opts := firestore.DefaultOptions()
	opts.Workloads = allowWorkloads
	res, err := firestore.Translate(serverRulesSrc, opts)
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	dir := t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		t.Fatal(err)
	}
	if legacyManifest {
		// Simulate a ruleset imported before this change by keeping only the
		// pre-change manifest fields in paths.json.
		p := filepath.Join(dir, firestore.ManifestFile)
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err != nil {
			t.Fatal(err)
		}
		kept := map[string]any{}
		for _, k := range []string{"version", "source", "types", "matches", "lookups", "values"} {
			if v, ok := obj[k]; ok {
				kept[k] = v
			}
		}
		out, err := json.MarshalIndent(kept, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, append(out, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatalf("load rules: %v", err)
	}
	m, err := firestore.LoadManifest(dir)
	if err != nil {
		t.Fatalf("load manifest: %v", err)
	}
	eng := rules.New(rs)
	api := &API{Log: l, Rules: eng, Firestore: m, Source: "//test/server-unmatched", AllowUnindexed: true}
	return &serverFixture{t: t, api: api, eng: eng, m: m, dir: dir}
}

// TestServerUnmatchedOps checks that a workload can get, list, create, update,
// delete, batch, transact, query, count, and sum documents in collections that
// no match statement covers.
func TestServerUnmatchedOps(t *testing.T) {
	f := newServerFixture(t, true, false)
	ctx := t.Context()
	w := Principal{AuthType: event.AuthWorkload, ID: serverRand("srv")}

	topColl := serverRand("Notifications_")
	subColl := serverRand("Internal_") + "/" + serverRand("t") + "/Jobs"
	for _, coll := range []string{topColl, subColl} {
		docPath := coll + "/" + serverRand("n")

		// Single create, update, delete.
		cr, err := f.api.Create(ctx, w, docPath, map[string]any{"msg": "hi", "amount": 10}, "")
		if err != nil {
			t.Fatalf("workload Create %s: %v", docPath, err)
		}
		if _, err := f.api.Update(ctx, w, docPath, map[string]any{"msg": "updated"}, []string{"msg"}, cr.Version, ""); err != nil {
			t.Fatalf("workload Update %s: %v", docPath, err)
		}
		// get and list authorization.
		for _, act := range []string{"get", "list"} {
			_, ok, err := f.api.Allowed(ctx, w, act, docPath, map[string]any{"msg": "updated"}, nil)
			if err != nil || !ok {
				t.Fatalf("workload Allowed(%q, %s): ok=%v err=%v, want true, nil", act, docPath, ok, err)
			}
		}
		if _, err := f.api.Delete(ctx, w, docPath, commitlog.Any, ""); err != nil {
			t.Fatalf("workload Delete %s: %v", docPath, err)
		}

		// Batch of create + set + delete on unmatched paths.
		b1 := coll + "/" + serverRand("b1")
		b2 := coll + "/" + serverRand("b2")
		br, err := f.api.Commit(ctx, w, CommitRequest{
			Writes: []BatchWrite{
				{Op: "create", Path: b1, Data: map[string]any{"amount": 5}},
				{Op: "set", Path: b2, Data: map[string]any{"amount": 7}},
			},
		})
		if err != nil {
			t.Fatalf("workload batch Commit on %s: %v", coll, err)
		}

		// Read-write transaction (reads b1 via authorize("get"), updates b1, deletes b2).
		txRes, err := f.api.Commit(ctx, w, CommitRequest{
			Reads: []ReadVersion{{Path: b1, Version: br.Writes[0].Version}},
			Writes: []BatchWrite{
				{Op: "update", Path: b1, Data: map[string]any{"amount": 6}, UpdateMask: []string{"amount"}},
				{Op: "delete", Path: b2},
			},
		})
		if err != nil {
			t.Fatalf("workload transaction Commit on %s: %v", coll, err)
		}

		// Read-only transaction verifying get on unmatched doc.
		if _, err := f.api.Commit(ctx, w, CommitRequest{
			Reads: []ReadVersion{{Path: b1, Version: txRes.Writes[0].Version}},
		}); err != nil {
			t.Fatalf("workload read-only transaction on %s: %v", coll, err)
		}

		// Single-collection query plan (limit > 0) and aggregation plan (limit == 0 for count/sum).
		for _, tc := range []struct {
			name  string
			limit int
		}{
			{"query", 1 + rand.IntN(50)},
			{"count/sum", 0},
		} {
			rf, err := f.api.planFilter(ctx, f.eng, w, coll, tc.limit)
			if err != nil {
				t.Fatalf("workload %s planFilter(%s): %v", tc.name, coll, err)
			}
			if rf.pred != nil {
				t.Errorf("workload %s planFilter(%s): got predicate %v, want nil (allow all)", tc.name, coll, rf.pred)
			}
		}
	}
}

// TestServerNoWorkloadsAndOldRuleset checks that -no-workloads and rulesets
// imported before this change still refuse workloads on unmatched collections,
// while default re-imported rulesets allow them.
func TestServerNoWorkloadsAndOldRuleset(t *testing.T) {
	ctx := t.Context()
	w := Principal{AuthType: event.AuthWorkload, ID: serverRand("srv")}
	coll := serverRand("notifications")
	docPath := coll + "/" + serverRand("n")

	// Default import allows workload.
	def := newServerFixture(t, true, false)
	if _, err := def.api.Create(ctx, w, docPath, map[string]any{"n": 1}, ""); err != nil {
		t.Fatalf("default import: workload Create %s failed: %v", docPath, err)
	}
	if rf, err := def.api.planFilter(ctx, def.eng, w, coll, 10); err != nil || rf.pred != nil {
		t.Fatalf("default import: workload query planFilter(%s) = (%+v, %v), want allow-all", coll, rf, err)
	}

	// Both -no-workloads and a pre-change manifest refuse workload on unmatched paths.
	for _, tc := range []struct {
		name           string
		allowWorkloads bool
		legacy         bool
	}{
		{"no-workloads", false, false},
		{"pre-change-ruleset", true, true},
	} {
		f := newServerFixture(t, tc.allowWorkloads, tc.legacy)
		p := coll + "/" + serverRand("x")

		if _, err := f.api.Create(ctx, w, p, map[string]any{"n": 1}, ""); !errors.Is(err, ErrDenied) {
			t.Errorf("%s: workload Create %s: got %v, want ErrDenied", tc.name, p, err)
		}
		if _, ok, err := f.api.Allowed(ctx, w, "get", p, map[string]any{"n": 1}, nil); err != nil || ok {
			t.Errorf("%s: workload Allowed(get, %s): ok=%v err=%v, want false, nil", tc.name, p, ok, err)
		}
		if _, ok, err := f.api.Allowed(ctx, w, "list", p, map[string]any{"n": 1}, nil); err != nil || ok {
			t.Errorf("%s: workload Allowed(list, %s): ok=%v err=%v, want false, nil", tc.name, p, ok, err)
		}
		if _, err := f.api.Commit(ctx, w, CommitRequest{
			Writes: []BatchWrite{{Op: "create", Path: p, Data: map[string]any{"n": 1}}},
		}); !errors.Is(err, ErrDenied) {
			t.Errorf("%s: workload batch Commit %s: got %v, want ErrDenied", tc.name, p, err)
		}
		if _, err := f.api.Query(ctx, w, QueryRequest{Query: query.Query{Collection: coll, Limit: 10}}); !errors.Is(err, ErrDenied) {
			t.Errorf("%s: workload Query %s: got %v, want ErrDenied", tc.name, coll, err)
		}
		if _, err := f.api.Aggregate(ctx, w, AggregateRequest{
			Query:        query.Query{Collection: coll},
			Aggregations: []query.Aggregation{{Alias: "n", Op: "count"}, {Alias: "s", Op: "sum", Field: "amount"}},
		}); !errors.Is(err, ErrDenied) {
			t.Errorf("%s: workload Aggregate %s: got %v, want ErrDenied", tc.name, coll, err)
		}
	}
}

// TestServerOthersStayOut checks that users, admin users, guests, and agents
// (standalone and delegated) stay refused on unmatched collections with the
// same "no match statement covers" error as today, while a workload is allowed.
func TestServerOthersStayOut(t *testing.T) {
	f := newServerFixture(t, true, false)
	ctx := t.Context()
	coll := serverRand("notifications")
	docPath := coll + "/" + serverRand("n")

	w := Principal{AuthType: event.AuthWorkload, ID: serverRand("srv")}
	if _, err := f.api.Create(ctx, w, docPath, map[string]any{"amount": 42}, ""); err != nil {
		t.Fatalf("workload Create %s failed: %v", docPath, err)
	}

	alice := serverRand("alice")
	others := []struct {
		name string
		p    Principal
	}{
		{"user", Principal{AuthType: event.AuthUser, ID: alice, UID: alice}},
		{"admin", Principal{AuthType: event.AuthUser, ID: serverRand("admin"), UID: serverRand("admin"), Roles: []string{"admin"}}},
		{"guest", Principal{AuthType: event.AuthUnauthenticated}},
		{"agent", Principal{AuthType: event.AuthAgent, ID: serverRand("agent")}},
		{"delegated-agent", Principal{AuthType: event.AuthAgent, ID: serverRand("agent"), OnBehalfOf: alice}},
		{"delegated-admin-agent", Principal{AuthType: event.AuthAgent, ID: serverRand("agent"), OnBehalfOf: alice, OnBehalfRoles: []string{"admin"}}},
	}

	for _, o := range others {
		p := coll + "/" + serverRand("o")
		if _, err := f.api.Create(ctx, o.p, p, map[string]any{"amount": 1}, ""); !errors.Is(err, ErrDenied) || !strings.Contains(err.Error(), "no match statement covers") {
			t.Errorf("%s Create %s: got %v, want ErrDenied with 'no match statement covers'", o.name, p, err)
		}
		if _, ok, err := f.api.Allowed(ctx, o.p, "get", docPath, map[string]any{"amount": 42}, nil); err != nil || ok {
			t.Errorf("%s Allowed(get, %s): ok=%v err=%v, want false, nil", o.name, docPath, ok, err)
		}
		if _, ok, err := f.api.Allowed(ctx, o.p, "list", docPath, map[string]any{"amount": 42}, nil); err != nil || ok {
			t.Errorf("%s Allowed(list, %s): ok=%v err=%v, want false, nil", o.name, docPath, ok, err)
		}
		if _, err := f.api.Commit(ctx, o.p, CommitRequest{
			Writes: []BatchWrite{{Op: "create", Path: p, Data: map[string]any{"amount": 1}}},
		}); !errors.Is(err, ErrDenied) || !strings.Contains(err.Error(), "no match statement covers") {
			t.Errorf("%s batch Commit %s: got %v, want ErrDenied with 'no match statement covers'", o.name, p, err)
		}
		if _, err := f.api.Query(ctx, o.p, QueryRequest{Query: query.Query{Collection: coll, Limit: 10}}); !errors.Is(err, ErrDenied) || !strings.Contains(err.Error(), "no match statement covers") {
			t.Errorf("%s Query %s: got %v, want ErrDenied with 'no match statement covers'", o.name, coll, err)
		}
		if _, err := f.api.Aggregate(ctx, o.p, AggregateRequest{
			Query:        query.Query{Collection: coll},
			Aggregations: []query.Aggregation{{Alias: "n", Op: "count"}, {Alias: "s", Op: "sum", Field: "amount"}},
		}); !errors.Is(err, ErrDenied) || !strings.Contains(err.Error(), "no match statement covers") {
			t.Errorf("%s Aggregate %s: got %v, want ErrDenied with 'no match statement covers'", o.name, coll, err)
		}
	}
}

// TestServerMatchedUnchanged checks that collections covered by a match
// statement behave exactly as before for users, strangers, guests, and workloads.
func TestServerMatchedUnchanged(t *testing.T) {
	ctx := t.Context()
	alice := serverRand("alice")
	bob := serverRand("bob")
	aliceP := Principal{AuthType: event.AuthUser, ID: alice, UID: alice}
	bobP := Principal{AuthType: event.AuthUser, ID: bob, UID: bob}
	guestP := Principal{AuthType: event.AuthUnauthenticated}
	w := Principal{AuthType: event.AuthWorkload, ID: serverRand("srv")}

	f := newServerFixture(t, true, false)
	post := "posts/" + serverRand("p")

	// Owner can create, update, get, and delete; stranger and guest cannot.
	cr, err := f.api.Create(ctx, aliceP, post, map[string]any{"owner": alice, "title": "a"}, "")
	if err != nil {
		t.Fatalf("owner Create %s: %v", post, err)
	}
	if _, err := f.api.Update(ctx, bobP, post, map[string]any{"title": "b"}, []string{"title"}, cr.Version, ""); !errors.Is(err, ErrDenied) {
		t.Errorf("stranger Update %s: got %v, want ErrDenied", post, err)
	}
	if _, err := f.api.Update(ctx, guestP, post, map[string]any{"title": "c"}, []string{"title"}, cr.Version, ""); !errors.Is(err, ErrDenied) {
		t.Errorf("guest Update %s: got %v, want ErrDenied", post, err)
	}
	if _, err := f.api.Update(ctx, aliceP, post, map[string]any{"title": "d"}, []string{"title"}, cr.Version, ""); err != nil {
		t.Errorf("owner Update %s: %v", post, err)
	}
	if _, ok, err := f.api.Allowed(ctx, aliceP, "get", post, map[string]any{"owner": alice}, nil); err != nil || !ok {
		t.Errorf("owner Allowed(get): ok=%v err=%v, want true, nil", ok, err)
	}
	if _, ok, err := f.api.Allowed(ctx, bobP, "get", post, map[string]any{"owner": alice}, nil); err != nil || ok {
		t.Errorf("stranger Allowed(get): ok=%v err=%v, want false, nil", ok, err)
	}
	if _, err := f.api.Delete(ctx, aliceP, post, commitlog.Any, ""); err != nil {
		t.Errorf("owner Delete %s: %v", post, err)
	}

	// Workload is allowed on matched collection by default, refused with -no-workloads.
	post2 := "posts/" + serverRand("p2")
	if _, err := f.api.Create(ctx, w, post2, map[string]any{"owner": alice}, ""); err != nil {
		t.Errorf("default workload Create %s: %v", post2, err)
	}
	noW := newServerFixture(t, false, false)
	if _, err := noW.api.Create(ctx, w, post2, map[string]any{"owner": alice}, ""); !errors.Is(err, ErrDenied) {
		t.Errorf("-no-workloads workload Create %s: got %v, want ErrDenied", post2, err)
	}
}

// TestServerDemo shows a server workload writing and querying an unmatched
// collection while users, admins, and -no-workloads remain refused.
func TestServerDemo(t *testing.T) {
	ctx := t.Context()
	f := newServerFixture(t, true, false)
	noW := newServerFixture(t, false, false)

	w := Principal{AuthType: event.AuthWorkload, ID: "notifier"}
	admin := Principal{AuthType: event.AuthUser, ID: "admin1", UID: "admin1", Roles: []string{"admin"}}
	path := "notifications/n1"

	_, crErr := f.api.Create(ctx, w, path, map[string]any{"msg": "hello", "amount": 5}, "")
	fmt.Printf("workload create %s (default import): %v\n", path, crErr)

	_, qErr := f.api.planFilter(ctx, f.eng, w, "notifications", 10)
	fmt.Printf("workload query notifications (default import): %v\n", qErr)

	_, aggErr := f.api.planFilter(ctx, f.eng, w, "notifications", 0)
	fmt.Printf("workload count/sum notifications (default import): %v\n", aggErr)

	_, admErr := f.api.Create(ctx, admin, "notifications/n2", map[string]any{"msg": "hi"}, "")
	fmt.Printf("admin user create notifications/n2: %v\n", admErr)

	_, noWErr := noW.api.Create(ctx, w, "notifications/n3", map[string]any{"msg": "hi"}, "")
	fmt.Printf("workload create notifications/n3 (-no-workloads): %v\n", noWErr)

	if crErr != nil || qErr != nil || aggErr != nil {
		t.Fatalf("workload was refused on unmatched collection: create=%v query=%v count/sum=%v", crErr, qErr, aggErr)
	}
	if !errors.Is(admErr, ErrDenied) || !errors.Is(noWErr, ErrDenied) {
		t.Fatalf("expected denial for admin (%v) and -no-workloads (%v)", admErr, noWErr)
	}
}
