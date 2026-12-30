package dataapi

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	cedar "github.com/cedar-policy/cedar-go/types"
	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
)

// narrowStaff has the documents that rules look up, by the last part of their
// path: every type of this test's rules that is looked up is /staff/{id}.
type narrowStaff map[string]map[string]any

func (s narrowStaff) Load(_ context.Context, uid cedar.EntityUID) (*rules.Loaded, error) {
	doc, ok := s[string(uid.ID)]
	if !ok {
		return nil, nil
	}
	return &rules.Loaded{Attrs: doc, Parents: []cedar.EntityUID{cedar.NewEntityUID("Collection", "staff")}}, nil
}

// narrowFixture serves the documents under rules that were imported with or
// without -no-workloads and that can look staff up, on another server.
func narrowFixture(t *testing.T, docs []whereverQueryDoc, staff narrowStaff, workloads bool, lines ...string) (*whereverQueryFixture, *rules.Engine) {
	t.Helper()
	opts := firestore.DefaultOptions()
	opts.Workloads = workloads
	src := "rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n" +
		strings.Join(lines, "\n") + "\n  }\n}\n"
	res, err := firestore.Translate(src, opts)
	if err != nil {
		t.Fatalf("Translate: %v\n%s", err, src)
	}
	if r := res.Report; len(r.Issues) > 0 || r.Translated != r.Allows {
		t.Fatalf("not all of the rules were translated:\n%s", r.Markdown())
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
	engine := rules.New(rs)
	engine.Loader = staff
	f := &whereverQueryFixture{t: t, api: &API{
		Store: groupedPG{docs}.store(t), Rules: groupedRulesClient(engine), Firestore: m,
		AllowUnindexed: true, Source: "//test/wherever-query", TrustPayloadHeader: true,
	}}
	if staff != nil {
		// The Data API finds what rules look up in the log, too.
		ns, err := server.NewServer(&server.Options{DontListen: true, JetStream: true, StoreDir: t.TempDir(), NoLog: true, NoSigs: true})
		if err != nil {
			t.Fatal(err)
		}
		go ns.Start()
		t.Cleanup(ns.Shutdown)
		if !ns.ReadyForConnections(10 * time.Second) {
			t.Fatal("JetStream unavailable")
		}
		nc, err := nats.Connect(nats.DefaultURL, nats.InProcessServer(ns))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(nc.Close)
		js, err := jetstream.New(nc)
		if err != nil {
			t.Fatal(err)
		}
		f.api.Log = &commitlog.Log{JS: js, Scope: scope}
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		if err := f.api.Log.Ensure(ctx, 1); err != nil {
			t.Fatal(err)
		}
		for id, doc := range staff {
			if st, out := f.post(&Claims{Sub: "seed", Kind: "workload"}, "/v1/documents/staff/"+id, doc); st != http.StatusCreated {
				t.Fatalf("staff %s: HTTP %d %v", id, st, out)
			}
		}
	}
	return f, engine
}

// narrowAsk is what who gets of a group: a query's status and paths, and a
// count's status and number.
func narrowAsk(f *whereverQueryFixture, who *Claims, group string) (int, []string, int, float64) {
	f.t.Helper()
	st, out := f.post(who, "/v1/query", map[string]any{"collectionGroup": group, "limit": 50})
	ast, aout := f.post(who, "/v1/aggregate", map[string]any{"collectionGroup": group, "aggregations": []map[string]any{{"alias": "n", "op": "count"}}})
	res, _ := aout["result"].(map[string]any)
	n, _ := res["n"].(float64)
	return st, whereverPaths(out), ast, n
}

// narrowWant checks that who gets exactly want, or with none a refusal.
func narrowWant(t *testing.T, f *whereverQueryFixture, what string, who *Claims, group string, want []string) {
	t.Helper()
	status := http.StatusOK
	if len(want) == 0 {
		status = http.StatusForbidden
	}
	want = slices.Sorted(slices.Values(want))
	st, got, ast, n := narrowAsk(f, who, group)
	if st != status || !slices.Equal(got, want) || ast != status || n != float64(len(want)) {
		t.Errorf("%s, %s in group %s: a query HTTP %d with %v, a count HTTP %d with %v, want HTTP %d with %v", what, who.Sub, group, st, got, ast, n, status, want)
	}
}

// A match whose wildcard comes first, but that is for some documents of the
// collection only or for another collection beside, above or below it, opens
// nothing, alone or next to a match that does open the collection.
func TestWhereverQueryNarrowWildcards(t *testing.T) {
	g, folder, below, one, ann := groupedName("notes"), groupedName("pub"), groupedName("parts"), groupedName("one"), groupedName("ann")
	var docs []whereverQueryDoc
	add := func(paths ...string) []string {
		for _, p := range paths {
			docs = append(docs, whereverQueryDoc{Path: p, Data: map[string]any{"score": len(docs)}, Seq: uint64(len(docs) + 1)})
		}
		return paths
	}
	inGroup := add(g+"/"+one, "rooms/r1/"+g+"/"+one, "rooms/"+folder+"/"+g+"/"+one, "rooms/"+folder+"/"+g+"/two", "a/b/c/d/"+g+"/three")
	inBelow := add(g+"/"+one+"/"+below+"/p1", "rooms/r1/"+g+"/"+one+"/"+below+"/p2", below+"/p3")
	add(g+"s/x1", "rooms/r1/my"+g+"/x2")
	open := func(group string) string {
		return fmt.Sprintf("match /{path=**}/%s/{id} { allow list: if request.auth.uid == '%s'; }", group, ann)
	}
	for _, wide := range []string{"/{path=**}/{coll}/{id}", "/{path=**}/" + g + "/{id}", "/{document=**}"} {
		rule := "match " + wide + " { allow list: if request.auth.uid == '" + ann + "'; }"
		f, _ := narrowFixture(t, docs, nil, true, rule)
		narrowWant(t, f, rule, &Claims{Sub: ann}, g, inGroup)
		narrowWant(t, f, rule, &Claims{Sub: "ben"}, g, nil)
	}
	for _, narrow := range []string{
		"/{path=**}/" + folder + "/" + g + "/{id}",
		"/{path=**}/rooms/" + folder + "/" + g + "/{id}",
		"/{path=**}/rooms/{room}/" + g + "/{id}",
		"/{path=**}/{room}/" + g + "/{id}",
		"/{path=**}/" + g + "/" + one,
		"/{path=**}/" + g + "/{id}/" + below + "/{part}",
		"/{path=**}/" + g + "/" + one + "/" + below + "/{part}",
		"/{path=**}/" + g + "s/{id}",
		"/{path=**}/my" + g + "/{id}",
		"/{path=**}/" + strings.ToUpper(g) + "/{id}",
	} {
		rule := "match " + narrow + " { allow read: if true; }"
		alone, _ := narrowFixture(t, docs, nil, true, rule)
		beside, _ := narrowFixture(t, docs, nil, true, rule, open(g), open(below))
		for _, group := range []struct {
			name string
			all  []string
		}{{g, inGroup}, {below, inBelow}} {
			narrowWant(t, alone, rule, &Claims{Sub: ann}, group.name, nil)
			narrowWant(t, beside, rule+" beside one for "+ann, &Claims{Sub: "ben"}, group.name, nil)
			narrowWant(t, beside, rule+" beside one for "+ann, &Claims{Sub: "helper", Kind: "agent", ActOnBehalf: "ben"}, group.name, nil)
			narrowWant(t, beside, rule+" beside one for "+ann, &Claims{Sub: ann}, group.name, group.all)
		}
		if t.Failed() {
			return
		}
	}
}

// Rules that were imported with -no-workloads hold for a workload too.
func TestWhereverQueryNoWorkloads(t *testing.T) {
	group, closed, ann := groupedName("cards"), groupedName("secrets"), groupedName("ann")
	docs := groupedPlaces(group, ann, "ben")
	docs[0].Data["public"], docs[1].Data["public"] = true, false
	for i, at := range []string{"", "x/y/"} {
		docs = append(docs, whereverQueryDoc{Path: fmt.Sprintf("%s%s/d%d", at, closed, i), Data: map[string]any{"public": false, "owner": ann, "score": 1}, Seq: uint64(len(docs) + 1)})
	}
	lines := []string{
		"match /{path=**}/" + group + "/{id} { allow list: if resource.data.public == true; }",
		"match /{path=**}/" + group + "/{id} { allow list: if request.auth != null && resource.data.owner == request.auth.uid; }",
		"match /{path=**}/" + closed + "/{id} { allow list: if false; }",
	}
	var all, public []string
	for _, d := range docs {
		if strings.Contains("/"+d.Path, "/"+group+"/") {
			all = append(all, d.Path)
			if d.Data["public"] == true {
				public = append(public, d.Path)
			}
		}
	}
	worker := &Claims{Sub: "worker", Kind: "workload"}
	held, _ := narrowFixture(t, docs, nil, false, lines...)
	narrowWant(t, held, "with -no-workloads", worker, group, public)
	narrowWant(t, held, "with -no-workloads", worker, closed, nil)
	free, _ := narrowFixture(t, docs, nil, true, lines...)
	narrowWant(t, free, "without -no-workloads", worker, group, all)
	narrowWant(t, free, "without -no-workloads", worker, closed, []string{closed + "/d0", "x/y/" + closed + "/d1"})
}

// narrowNoPlans is a rules engine that can only say yes or no to one document.
type narrowNoPlans struct{ engine *rules.Engine }

func (n narrowNoPlans) Evaluate(ctx context.Context, r rules.Request) (rules.Decision, error) {
	return n.engine.Evaluate(ctx, r)
}

// Where the rules can't be turned into a filter beforehand, each document that a
// query finds is held against the matches for the group, not those for its place.
func TestWhereverQueryWithoutPlans(t *testing.T) {
	group, fixed, ann := groupedName("tasks"), groupedName("plans"), groupedName("ann")
	var docs []whereverQueryDoc
	mine := map[string][]string{}
	for i, owner := range []string{ann, "ben", ann, "ben", ann} {
		for _, g := range []string{group, fixed} {
			p := fmt.Sprintf("teams/t%d/%s/d%d", i%2, g, i)
			docs = append(docs, whereverQueryDoc{Path: p, Data: map[string]any{"owner": owner}, Seq: uint64(len(docs) + 1)})
			if owner == ann {
				mine[g] = append(mine[g], p)
			}
		}
	}
	f, engine := narrowFixture(t, docs, nil, true,
		"match /teams/{team}/"+group+"/{id} { allow read: if true; }",
		"match /teams/{team}/"+fixed+"/{id} { allow read: if true; }",
		"match /{path=**}/"+group+"/{id} { allow list: if resource.data.owner == request.auth.uid; }",
	)
	f.api.Rules = narrowNoPlans{engine}
	for _, c := range []struct {
		who, group, owner string
		want              []string
	}{
		{ann, group, ann, mine[group]},
		{ann, group, "", nil},
		{"ben", group, ann, nil},
		{ann, fixed, ann, nil},
		{ann, fixed, "", nil},
	} {
		body := map[string]any{"collectionGroup": c.group, "limit": 20}
		if c.owner != "" {
			body["where"] = []map[string]any{{"field": "owner", "op": "==", "value": c.owner}}
		}
		status := http.StatusOK
		if c.want == nil {
			status = http.StatusForbidden
		}
		if st, out := f.post(&Claims{Sub: c.who}, "/v1/query", body); st != status || !slices.Equal(whereverPaths(out), slices.Sorted(slices.Values(c.want))) {
			t.Errorf("%s asks for %s of owner %q: HTTP %d %v, want HTTP %d with %v", c.who, c.group, c.owner, st, out, status, c.want)
		}
	}
}

// A rule that looks another document up is asked with it, for a group as for one
// collection, where each document that a query finds is held against the rules.
func TestWhereverQueryLooksUp(t *testing.T) {
	reports, letters, boxes := groupedName("reports"), groupedName("letters"), groupedName("boxes")
	ann, ben, cyd := groupedName("ann"), groupedName("ben"), groupedName("cyd")
	role, red, blue := groupedName("reader"), groupedName("red"), groupedName("blue")
	staff := narrowStaff{ann: {"role": role, "team": red}, ben: {"role": "guest", "team": blue}}
	var docs []whereverQueryDoc
	having := map[string][]string{}
	for _, group := range []string{reports, letters, boxes} {
		for i, at := range rand.Perm(9) {
			team := []string{red, blue, "green"}[i%3]
			path := fmt.Sprintf("%s%s/d%d", []string{"", "sites/s1/", "sites/s2/", "a/b/c/d/"}[at%4], group, at)
			docs = append(docs, whereverQueryDoc{Path: path, Data: map[string]any{"team": team}, Seq: uint64(len(docs) + 1)})
			having[group+team] = append(having[group+team], path)
		}
	}
	shelf := groupedName("shelf") // which only a match for one place covers
	docs = append(docs, whereverQueryDoc{Path: "sites/s1/" + shelf + "/d1", Data: map[string]any{"team": red}, Seq: uint64(len(docs) + 1)})
	f, engine := narrowFixture(t, docs, staff, true,
		"match /sites/{s}/"+shelf+"/{id} { allow list: if me().role == '"+role+"'; }",
		"match /staff/{id} { allow get: if request.auth.uid == id; }",
		"function me() { return get(/databases/$(database)/documents/staff/$(request.auth.uid)).data; }",
		"match /{path=**}/"+reports+"/{id} { allow list: if me().role == '"+role+"'; }",
		"match /{path=**}/"+letters+"/{id} { allow list: if resource.data.team == me().team; }",
		"match /{path=**}/"+boxes+"/{id} { allow list: if exists(/databases/$(database)/documents/staff/$(request.auth.uid)); }",
	)
	f.api.Rules = narrowNoPlans{engine}
	for _, c := range []struct {
		who, group, team string
		ok               bool
	}{
		{ann, reports, red, true},
		{ann, reports, "green", true},
		{ben, reports, blue, false},
		{cyd, reports, red, false}, // whose document isn't there
		{ann, letters, red, true},
		{ann, letters, blue, false},
		{ben, letters, blue, true},
		{ben, letters, red, false},
		{ann, boxes, blue, true},
		{ben, boxes, blue, true},
		{cyd, boxes, blue, false},
		{ann, shelf, red, false},
	} {
		for _, who := range []*Claims{{Sub: c.who}, {Sub: "helper", Kind: "agent", ActOnBehalf: c.who}} {
			status, want := http.StatusForbidden, []string(nil)
			if c.ok {
				status, want = http.StatusOK, slices.Sorted(slices.Values(having[c.group+c.team]))
			}
			st, out := f.post(who, "/v1/query", map[string]any{"collectionGroup": c.group, "limit": 20,
				"where": []map[string]any{{"field": "team", "op": "==", "value": c.team}}})
			if st != status || !slices.Equal(whereverPaths(out), want) {
				t.Errorf("%+v asks for %s of %s: HTTP %d %v, want HTTP %d with %v", *who, c.group, c.team, st, out, status, want)
			}
		}
	}
}
