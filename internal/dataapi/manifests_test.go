package dataapi

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/rollout"
	"github.com/ns-consult/flyerbase/internal/ruledata"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// Two rulesets that look up the same two documents, numbered the other way
// round: with the other's manifest, each would take an editor for an admin.
const (
	editorsFirst = `service cloud.firestore { match /databases/{db}/documents {
  match /pages/{id} {
    allow read: if get(/databases/$(db)/documents/teams/editors).data.who == request.auth.uid;
    allow write: if get(/databases/$(db)/documents/teams/admins).data.who == request.auth.uid;
  }
} }`
	adminsFirst = `service cloud.firestore { match /databases/{db}/documents {
  match /a/{id} { allow read: if get(/databases/$(db)/documents/teams/admins).data.who == request.auth.uid; }
  match /pages/{id} {
    allow write: if get(/databases/$(db)/documents/teams/admins).data.who == request.auth.uid;
    allow read: if get(/databases/$(db)/documents/teams/editors).data.who == request.auth.uid;
  }
} }`
	// Looks at the finished batch, which the two above don't.
	withAfterRule = `service cloud.firestore { match /databases/{db}/documents {
  match /{path=**} { allow write: if getAfter(/databases/$(db)/documents/teams/admins).data.who == request.auth.uid; }
} }`
)

func importedSet(t testing.TB, src string) (*rules.RuleSet, string) {
	t.Helper()
	res, err := firestore.Translate(src, firestore.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		t.Fatal(err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	return rs, dir
}

// changingRules is a Data API that asks a rules service over HTTP, and that
// service's engine.
func changingRules(t testing.TB, rs *rules.RuleSet, dir string) (*API, *rules.Engine) {
	t.Helper()
	_, js := testenv.NATS(t)
	l := &commitlog.Log{JS: js, Scope: scope}
	if err := l.Ensure(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	m, err := firestore.LoadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	teams := map[string]string{}
	for _, kv := range strings.Split(m.EntitiesFlag(), ",") {
		k, v, _ := strings.Cut(kv, "=")
		teams[k] = v
	}
	eng := rules.New(rs)
	eng.Loader = ruledata.Loader{Log: l, Collections: teams}
	srv := httptest.NewServer(rules.Handler(eng))
	t.Cleanup(srv.Close)
	c := &rules.Client{BaseURL: srv.URL}
	ms, err := NewManifests(c, dir)
	if err != nil {
		t.Fatal(err)
	}
	a := &API{Log: l, Rules: c, Firestore: ms.Live(), Manifests: ms, Source: "//test"}
	for path, who := range map[string]string{"teams/editors": "ed", "teams/second": "ed", "teams/third": "ed", "teams/admins": "ada"} {
		ev, err := event.New(event.DocumentCreated, path, event.Origin{Source: "//test", AuthType: event.AuthSystem}, event.DocumentData{New: map[string]any{"who": who}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := l.Append(t.Context(), path, commitlog.Any, ev); err != nil {
			t.Fatal(err)
		}
	}
	return a, eng
}

func user(uid string) Principal { return Principal{AuthType: event.AuthUser, ID: uid, UID: uid} }

func says(t *testing.T, a *API, p Principal, action, path string) bool {
	t.Helper()
	doc := map[string]any{"title": "x"}
	_, err := a.decideFirestore(t.Context(), p, action, path, doc, doc, nil)
	if err != nil && !errors.Is(err, ErrDenied) {
		t.Errorf("%s may %s %s: %v", p.ID, action, path, err)
	}
	return err == nil
}

// The rules change back and forth while requests come in. Every ruleset gives
// the same answers here, so any other one is a request that was put to a
// ruleset with the manifest of another.
func TestRulesChangeUnderLoad(t *testing.T) {
	one, dir := importedSet(t, editorsFirst)
	two, _ := importedSet(t, adminsFirst)
	if one.ManifestID == two.ManifestID {
		t.Fatal("the manifests are the same")
	}
	a, eng := changingRules(t, one, dir)

	// It is a test only if the other's manifest gives a wrong answer.
	eng.Use(two)
	old := *a
	old.Manifests = nil
	if says(t, &old, user("ed"), "get", "pages/p") || !says(t, &old, user("ada"), "get", "pages/p") {
		t.Fatal("with the other's manifest, a ruleset should take the admin for the editor")
	}

	ctx, stop := context.WithTimeout(t.Context(), 2*time.Second)
	defer stop()
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for ctx.Err() == nil {
				for _, c := range []struct {
					who, action string
					want        bool
				}{{"ed", "get", true}, {"ed", "update", false}, {"ada", "get", false}, {"ada", "update", true}} {
					if got := says(t, a, user(c.who), c.action, "pages/p"); got != c.want {
						t.Errorf("%s may %s: %v", c.who, c.action, got)
						return
					}
				}
			}
		})
	}
	for n := 0; ctx.Err() == nil; n++ {
		eng.Use([]*rules.RuleSet{one, two}[n%2])
		time.Sleep(100 * time.Millisecond)
	}
	wg.Wait()
}

// In a canary, an agent and the user it acts for can be decided by two rulesets.
func TestCanaryOfImportedRules(t *testing.T) {
	one, dir := importedSet(t, editorsFirst)
	two, _ := importedSet(t, adminsFirst)
	a, eng := changingRules(t, one, dir)
	eng.Stage("r", two, rollout.Traffic{Stable: one.Revision, Weight: 50, Mirror: true})
	for i := range 40 {
		if says(t, a, user(fmt.Sprint("nobody", i)), "get", "pages/p") {
			t.Error("somebody who is in no team may read")
		}
		// Only the candidate covers /a, so only its cohort gets to the rules.
		p := Principal{AuthType: event.AuthAgent, ID: fmt.Sprint("agent", i), OnBehalfOf: "ed", Hops: 1}
		if _, err := a.decideFirestore(t.Context(), p, "get", "pages/p", map[string]any{}, nil, nil); err != nil && !errors.Is(err, ErrDenied) {
			t.Errorf("agent %d: %v", i, err)
		}
	}
	for _, c := range []struct {
		who, action string
		want        bool
	}{{"ed", "get", true}, {"ada", "update", true}, {"ada", "get", false}, {"ed", "update", false}} {
		if got := says(t, a, user(c.who), c.action, "pages/p"); got != c.want {
			t.Errorf("%s may %s: %v", c.who, c.action, got)
		}
	}
}

// A path that only the new rules cover is allowed at once to whom they decide.
func TestPathThatOnlyTheNewRulesCover(t *testing.T) {
	one, dir := importedSet(t, editorsFirst)
	two, _ := importedSet(t, adminsFirst)
	a, eng := changingRules(t, one, dir)
	if says(t, a, user("ada"), "get", "a/x") {
		t.Fatal("no match covers /a in the old rules")
	}
	eng.Use(two)
	if !says(t, a, user("ada"), "get", "a/x") {
		t.Error("the new rules let ada read /a")
	}
	if err := a.Manifests.refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := a.current().manifestID; got != two.ManifestID {
		t.Errorf("follows %s, not %s", got, two.ManifestID)
	}
	eng.Use(one) // rolled back
	if says(t, a, user("ada"), "get", "a/x") {
		t.Error("a rollback leaves /a open")
	}
}

// A batch that was begun under rules that don't look at the finished batch, and
// is decided by some that do, is worked out for them.
func TestBatchUnderRulesThatNowLookAtTheFinishedBatch(t *testing.T) {
	one, dir := importedSet(t, editorsFirst)
	after, _ := importedSet(t, withAfterRule)
	a, eng := changingRules(t, one, dir)
	eng.Use(after)
	// eve makes herself the admin in the same batch, as getAfter() sees it.
	_, err := a.Commit(t.Context(), user("eve"), CommitRequest{Writes: []BatchWrite{
		{Op: "set", Path: "pages/new", Data: map[string]any{"title": "x"}},
		{Op: "set", Path: "teams/admins", Data: map[string]any{"who": "eve"}},
	}})
	if err != nil {
		t.Fatalf("both writes see teams/admins as the batch leaves it: %v", err)
	}
}

func TestPlanWithTheLiveManifest(t *testing.T) {
	one, dir := importedSet(t, editorsFirst)
	two, _ := importedSet(t, adminsFirst)
	a, eng := changingRules(t, one, dir)
	eng.Use(two)
	pl := a.Rules.(Planner)
	if rf, err := a.planFilter(t.Context(), pl, user("ed"), "pages", 10); err != nil || rf.pred != nil {
		t.Errorf("ed may list all pages: %+v, %v", rf, err)
	}
	if _, err := a.planFilter(t.Context(), pl, user("ada"), "pages", 10); !errors.Is(err, ErrDenied) {
		t.Errorf("ada may list no pages: %v", err)
	}
}

func TestManifestsNeedPaths(t *testing.T) {
	if _, err := NewManifests(nil, t.TempDir()); err == nil || !strings.Contains(err.Error(), "paths.json") {
		t.Errorf("error %v names no paths.json", err)
	}
}
