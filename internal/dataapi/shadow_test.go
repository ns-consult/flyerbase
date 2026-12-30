package dataapi

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/rollout"
	"github.com/ns-consult/flyerbase/internal/rules"
)

// Shows pages to the admin, where editorsFirst shows them to the editor; covers
// /a, and not /b; counts what it looks up in another order.
const adminsRead = `service cloud.firestore { match /databases/{db}/documents {
  match /pages/{id} {
    allow read: if get(/databases/$(db)/documents/teams/admins).data.who == request.auth.uid;
    allow write: if get(/databases/$(db)/documents/teams/admins).data.who == request.auth.uid;
  }
  match /a/{id} { allow read: if get(/databases/$(db)/documents/teams/editors).data.who == request.auth.uid; }
} }`

type divergences struct {
	mu   sync.Mutex
	seen []string
}

func (d *divergences) Record(context.Context, rules.Request, rules.Decision) {}

func (d *divergences) Diverged(_ context.Context, r rules.Request, enforced, shadow rules.Decision) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.seen = append(d.seen, fmt.Sprintf("%s %s %s %t %t", r.Subject.ID, r.Action, r.Resource.ID, enforced.Allow, shadow.Allow))
	if enforced.ID == "" || enforced.ID != shadow.ID || enforced.Revision == shadow.Revision || len(shadow.Errors) > 0 {
		d.seen = append(d.seen, fmt.Sprintf("wrong decisions: %+v %+v", enforced, shadow))
	}
}

func (d *divergences) take() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := d.seen
	d.seen = nil
	slices.Sort(out)
	return out
}

func wantDiverged(t *testing.T, d *divergences, what string, want ...string) {
	t.Helper()
	if got := d.take(); !slices.Equal(got, want) {
		t.Errorf("%s: diverged %q, want %q", what, got, want)
	}
}

// askers are a data API that asks over HTTP, and one with the engine in process.
func askers(t *testing.T, a *API, eng *rules.Engine, test func(t *testing.T, a *API)) {
	t.Run("service", func(t *testing.T) { test(t, a) })
	in := *a
	in.Rules = eng
	t.Run("in process", func(t *testing.T) { test(t, &in) })
}

func TestShadowWithItsOwnManifest(t *testing.T) {
	one, dir := importedSet(t, editorsFirst)
	same, _ := importedSet(t, adminsFirst)
	other, _ := importedSet(t, adminsRead)
	a, eng := changingRules(t, one, dir)
	d := &divergences{}
	eng.Sink = d
	shadow := func(rs *rules.RuleSet) {
		eng.Stage("r", rs, rollout.Traffic{Stable: one.Revision, Mirror: true})
	}
	askers(t, a, eng, func(t *testing.T, a *API) {
		all := func() {
			for _, who := range []string{"ed", "ada"} {
				if got := says(t, a, user(who), "get", "pages/p"); got != (who == "ed") {
					t.Errorf("%s may read: %v", who, got)
				}
				if got := says(t, a, user(who), "update", "pages/p"); got != (who == "ada") {
					t.Errorf("%s may write: %v", who, got)
				}
			}
		}
		shadow(same)
		all()
		wantDiverged(t, d, "rules that mean the same")
		shadow(other)
		all()
		wantDiverged(t, d, "rules that show pages to others", "ada get p false true", "ed get p true false")

		// Paths that only one of the two covers.
		if says(t, a, user("ed"), "get", "a/x") {
			t.Error("the live rules don't cover /a")
		}
		wantDiverged(t, d, "a path that only the shadow covers", "ed get x false true")
		says(t, a, user("ed"), "get", "b/x")
		wantDiverged(t, d, "a path that neither covers")

		// The agent may do what its user may; each half is compared.
		agent := Principal{AuthType: event.AuthAgent, ID: "bot", OnBehalfOf: "ed", Hops: 1}
		_, _ = a.decideFirestore(t.Context(), agent, "get", "pages/p", map[string]any{}, nil, nil)
		if got := d.take(); len(got) == 0 {
			t.Error("nothing is compared for an agent's user")
		}

		// A page of results: one question about each.
		var docs []projection.Doc
		for i := range 300 {
			docs = append(docs, projection.Doc{Path: fmt.Sprintf("pages/%03d", i), Data: map[string]any{"title": "x"}})
		}
		may, err := a.mayListImported(t.Context(), user("ed"), "", docs, nil)
		if err != nil || slices.Contains(may, false) {
			t.Errorf("ed may list all pages: %v", err)
		}
		if got := d.take(); len(got) != 300 || got[0] != "ed list 000 true false" || got[299] != "ed list 299 true false" {
			t.Errorf("%d divergences for a page of 300: %.200q", len(got), got)
		}
	})
}

// In the candidate's cohort the live rules are the shadow.
func TestCanaryComparesWithTheLiveRules(t *testing.T) {
	one, dir := importedSet(t, editorsFirst)
	other, _ := importedSet(t, adminsRead)
	a, eng := changingRules(t, one, dir)
	d := &divergences{}
	eng.Sink = d
	eng.Stage("r", other, rollout.Traffic{Stable: one.Revision, Weight: 99, Mirror: true})
	askers(t, a, eng, func(t *testing.T, a *API) {
		if !says(t, a, user("ada"), "get", "pages/p") {
			t.Skip("ada is among the one in a hundred of the live rules")
		}
		wantDiverged(t, d, "ada, who the candidate lets in", "ada get p true false")
	})
}

// What goes wrong with a shadow changes no answer.
func TestShadowThatCantBeAsked(t *testing.T) {
	one, dir := importedSet(t, editorsFirst)
	after, _ := importedSet(t, withAfterRule)
	a, eng := changingRules(t, one, dir)
	d := &divergences{}
	eng.Sink = d
	eng.Stage("r", after, rollout.Traffic{Stable: one.Revision, Mirror: true})
	askers(t, a, eng, func(t *testing.T, a *API) {
		// The live rules don't look at the finished batch, so it isn't there.
		ctx := withWholeBatch(t.Context(), false)
		doc := map[string]any{"title": "x"}
		if _, err := a.decideFirestore(ctx, user("ada"), "update", "pages/p", doc, doc, nil); err != nil {
			t.Error(err)
		}
		if _, err := a.decideFirestore(ctx, user("ed"), "update", "pages/p", doc, doc, nil); !errors.Is(err, ErrDenied) {
			t.Error(err)
		}
		wantDiverged(t, d, "nothing was asked")
	})
}

func TestShadowOfAServerWithoutARule(t *testing.T) {
	one, dir := importedSet(t, adminsFirst)
	two, _ := importedSet(t, editorsFirst) // doesn't cover /a
	a, eng := changingRules(t, one, dir)
	d := &divergences{}
	eng.Sink = d
	eng.Stage("r", two, rollout.Traffic{Stable: one.Revision, Mirror: true})
	p := Principal{AuthType: event.AuthWorkload, ID: "server"}
	_, err := a.decideFirestore(t.Context(), p, "get", "a/x", map[string]any{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Taken for a no, it would diverge.
	wantDiverged(t, d, "a server where the shadow has no rule")
}
