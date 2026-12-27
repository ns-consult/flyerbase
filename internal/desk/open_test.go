package desk

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// opener is a signed-in person who may open problems.
var opener = caller.Claims{Sub: "nora", Roles: []string{"problem-owner"}}

// problemFile describes a problem with every field a file can set, and
// more lines when there are any.
func problemFile(name string) string {
	return `apiVersion: flyerbase.dev/v1alpha1
kind: Problem
metadata:
  name: ` + name + `
spec:
  title: Better maps
  description: Draw the map people want.
  repository: https://github.com/acme/maps
  visibility: public
  houseAgents: [planner, lock-assistant]
  maxLeases: 3
  maxAttempts: 4
  budget: 2000000
  budgetPer: week
`
}

func (w *world) open(claims caller.Claims, file string, check bool) (Opened, error) {
	return w.desk.Open(context.Background(), as(w.url, claims), claims.Sub, file, check)
}

// A person opens a problem from its file, and owns it and locks for it.
// Opening it again changes what the file changed and nothing else.
func TestOpen(t *testing.T) {
	w := newWorld(t)
	file := problemFile("maps")
	if o, err := w.open(opener, file, true); err != nil || !reflect.DeepEqual(o, Opened{Problem: "maps", Title: "Better maps", New: true, Checked: true}) {
		t.Fatalf("a check says %+v, %v", o, err)
	}
	if _, err := w.desk.Data.Get(context.Background(), "problems/maps"); status(err) != 404 {
		t.Fatalf("a check opened the problem: %v", err)
	}
	if o, err := w.open(opener, file, false); err != nil || !reflect.DeepEqual(o, Opened{Problem: "maps", Title: "Better maps", New: true}) {
		t.Fatalf("opened %+v, %v", o, err)
	}
	want := map[string]any{"owner": "nora", "title": "Better maps", "description": "Draw the map people want.",
		"repository": "https://github.com/acme/maps", "visibility": "public", "members": []any{}, "lockers": []any{"nora"},
		"houseAgents": []any{"planner", "lock-assistant"}, "maxLeases": 3.0, "maxAttempts": 4.0, "budget": 2e6, "budgetPer": "week", "createdAt": stamp(w.clock)}
	doc := w.get("problems/maps")
	if !reflect.DeepEqual(doc, want) {
		t.Fatalf("the problem is %v, want %v", doc, want)
	}
	checkSchema(t, "problems", doc)

	// The owner asks others in, and they stay when the file changes.
	w.write(opener, update("problems/maps", map[string]any{"members": []any{"alice"}, "lockers": []any{"nora", "lena"}}))
	w.advance(time.Hour)
	if o, err := w.open(opener, file, false); err != nil || !reflect.DeepEqual(o, Opened{Problem: "maps", Title: "Better maps"}) {
		t.Fatalf("the same file again: %+v, %v", o, err)
	}
	file = `{apiVersion: flyerbase.dev/v1alpha1, kind: Problem, metadata: {name: maps}, spec: {
  title: The best maps, repository: "https://github.com/acme/maps", maxAttempts: 4}}`
	changed := []string{"title", "description", "visibility", "houseAgents", "maxLeases", "budget", "budgetPer"}
	if o, err := w.open(opener, file, true); err != nil || !reflect.DeepEqual(o, Opened{Problem: "maps", Title: "The best maps", Changed: changed, Checked: true}) {
		t.Fatalf("a check of a changed file: %+v, %v", o, err)
	}
	if doc := w.get("problems/maps"); doc["title"] != "Better maps" {
		t.Fatalf("a check changed the problem: %v", doc)
	}
	if o, err := w.open(opener, file, false); err != nil || !reflect.DeepEqual(o, Opened{Problem: "maps", Title: "The best maps", Changed: changed}) {
		t.Fatalf("a changed file: %+v, %v", o, err)
	}
	for _, f := range []string{"description", "maxLeases", "budget", "budgetPer"} {
		delete(want, f)
	}
	want["title"], want["visibility"], want["houseAgents"] = "The best maps", "members", []any{}
	want["members"], want["lockers"] = []any{"alice"}, []any{"nora", "lena"}
	doc = w.get("problems/maps")
	if !reflect.DeepEqual(doc, want) {
		t.Fatalf("the problem is %v, want %v", doc, want)
	}
	checkSchema(t, "problems", doc)
}

// The owner has members' changes wait before they go on the branch, and stops that.
func TestOpenHoldsMembers(t *testing.T) {
	w := newWorld(t)
	for _, c := range []struct {
		says  string
		new   bool
		holds bool
	}{{"  branch: beta\n", true, false}, {"  branch: beta\n  holdMembers: true\n", false, true}, {"  branch: beta\n", false, false}} {
		o, err := w.open(opener, problemFile("maps")+c.says, false)
		if err != nil || o.New != c.new || !c.new && !slices.Equal(o.Changed, []string{"holdMembers"}) {
			t.Fatalf("a file that ends in %q: %+v, %v", c.says, o, err)
		}
		doc := w.get("problems/maps")
		if _, has := doc["holdMembers"]; has != c.holds || problemOf("maps", doc).holdMembers != c.holds {
			t.Fatalf("a file that ends in %q makes the problem %v", c.says, doc)
		}
		checkSchema(t, "problems", doc)
	}
}

// Who may not open or change a problem, and what a file can't change.
// The owner has the rules lock a task's tests, and has the gaps closed that the last
// attack on them finds. Without the first, the second says nothing.
func TestOpenClosesGaps(t *testing.T) {
	w := newWorld(t)
	turn := func(says string, changed []string, want problem) {
		t.Helper()
		o, err := w.open(opener, problemFile("maps")+says, false)
		if err != nil || !slices.Equal(o.Changed, changed) {
			t.Fatalf("a file that ends in %q: %+v, %v", says, o, err)
		}
		doc := w.get("problems/maps")
		if p := problemOf("maps", doc); p.lockAfter != want.lockAfter || p.closeGaps != want.closeGaps {
			t.Fatalf("a file that ends in %q makes it lock after %d attacks, and closes the gaps: %v", says, p.lockAfter, p.closeGaps)
		}
		if _, has := doc["closeGaps"]; has != want.closeGaps {
			t.Fatalf("the problem is %v", doc)
		}
		checkSchema(t, "problems", doc)
	}
	turn("  lockAfterAttacks: 1\n  closeGaps: true\n", nil, problem{lockAfter: 1, closeGaps: true})
	turn("  lockAfterAttacks: 2\n", []string{"lockAfterAttacks", "closeGaps"}, problem{lockAfter: 2})
	turn("  lockAfterAttacks: 2\n  closeGaps: false\n", nil, problem{lockAfter: 2})
	turn("  lockAfterAttacks: 2\n  closeGaps: true\n", []string{"closeGaps"}, problem{lockAfter: 2, closeGaps: true})
	turn("", []string{"lockAfterAttacks", "closeGaps"}, problem{})
	if p := problemOf("p", map[string]any{"closeGaps": true}); p.closeGaps {
		t.Fatal("it closes the gaps that no attack finds")
	}
}

func TestOpenRefuses(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	if _, err := w.open(opener, problemFile("maps"), false); err != nil {
		t.Fatal(err)
	}
	const noRoleSays = "opening a problem takes the problem-owner role, which whoever runs this desk grants"
	noRole, nobody, other := opener, opener, opener
	noRole.Roles, nobody.Sub, other.Sub = nil, "", "omar"
	for _, c := range []struct {
		name   string
		claims caller.Claims
		file   string
		want   string
		is     error
	}{
		{"nobody", nobody, problemFile("new"), "opening a problem is a person's act", ErrNotAllowed},
		{"no role", noRole, problemFile("new"), noRoleSays, ErrNotAllowed},
		{"someone else's problem", other, problemFile("maps"), "the name maps is taken by a problem that someone else owns", ErrNotAllowed},
		{"a file that doesn't load", opener, problemFile("new") + "  owner: nora\n", `unknown field "owner"`, problems.ErrProblem},
		{"another repository", opener, strings.Replace(problemFile("maps"), "acme/maps", "acme/atlas", 1),
			"problem maps is on https://github.com/acme/maps, and its file says https://github.com/acme/atlas: a problem's repository never changes", nil},
		{"no repository any more", opener, strings.Replace(problemFile("maps"), "  repository: https://github.com/acme/maps\n", "", 1),
			"problem maps is on https://github.com/acme/maps, and its file says none", nil},
		{"a repository for one without", olivia, strings.Replace(problemFile("p1"), "acme/maps", "acme/app", 1),
			"problem p1 is on no repository, and its file says https://github.com/acme/app", nil},
	} {
		for _, check := range []bool{true, false} {
			if check && c.want == noRoleSays {
				continue // the rules say so only when it is written
			}
			o, err := w.open(c.claims, c.file, check)
			if err == nil || !strings.Contains(err.Error(), c.want) || (c.is != nil && !errors.Is(err, c.is)) || !reflect.DeepEqual(o, Opened{}) {
				t.Errorf("%s (check %v): %+v, %v, want an error saying %q", c.name, check, o, err, c.want)
			}
		}
	}
	if _, err := w.desk.Data.Get(ctx, "problems/new"); status(err) != 404 {
		t.Errorf("a refused problem was opened: %v", err)
	}
	if p := w.get("problems/maps"); p["owner"] != "nora" || p["repository"] != "https://github.com/acme/maps" {
		t.Errorf("a refused change went through: %v", p)
	}
}

// A problem's file can name the branch that its work collects on, and another
// one later, or none, but not while the branch has work that no release has
// taken: it would be left there.
func TestOpenNamesABranch(t *testing.T) {
	w := newWorld(t)
	w.write(olivia, update("problems/p1", map[string]any{"visibility": "members"}))
	file := func(branch string) string {
		f := problemFile("maps")
		if branch != "" {
			f += "  branch: " + branch + "\n"
		}
		return f
	}
	if _, err := w.open(opener, file("beta"), false); err != nil {
		t.Fatal(err)
	}
	doc := w.get("problems/maps")
	if doc["branch"] != "beta" {
		t.Fatalf("the problem is %v", doc)
	}
	checkSchema(t, "problems", doc)
	turn := func(branch, now string) {
		t.Helper()
		if o, err := w.open(opener, file(branch), false); err != nil || !reflect.DeepEqual(o.Changed, []string{"branch"}) {
			t.Fatalf("%+v, %v", o, err)
		}
		if got := branchOf(w.get("problems/maps")); got != now {
			t.Fatalf("its work collects on %q, want %q", got, now)
		}
	}
	turn("", "")
	turn("team/beta", "team/beta")
	turn("beta", "beta")

	holds := func(op string, changes ...any) {
		t.Helper()
		data := map[string]any{"problem": "maps", "branch": "beta", "commit": commitOf("b1"), "into": commitOf("e0"), "changes": changes, "at": stamp(w.now())}
		wr := create("branches/maps", data)
		if op == "update" {
			delete(data, "problem")
			wr = update("branches/maps", data)
		}
		w.write(checkerClaims, wr)
	}
	one := map[string]any{"task": "m1", "handin": "h1", "head": passedHead}
	holds("create", one)
	for branch, says := range map[string]string{"": "no branch", "next": "next"} {
		for _, check := range []bool{true, false} {
			o, err := w.open(opener, file(branch), check)
			if want := "problem maps has 1 change on beta that no release has taken to the main branch yet, and its file says " + says + ": release or turn down what is on it first"; err == nil || err.Error() != want || !reflect.DeepEqual(o, Opened{}) {
				t.Errorf("%q (check %v): %+v, %v, want %q", branch, check, o, err, want)
			}
		}
	}
	if o, err := w.open(opener, strings.Replace(file("beta"), "budget: 2000000", "budget: 3000000", 1), false); err != nil || !reflect.DeepEqual(o.Changed, []string{"budget"}) {
		t.Fatalf("another change: %+v, %v", o, err)
	}
	holds("update")
	if o, err := w.open(opener, file(""), false); err != nil || !reflect.DeepEqual(o.Changed, []string{"budget", "branch"}) {
		t.Fatalf("once it is empty: %+v, %v", o, err)
	}
}

// The projection can be behind the log, and someone can change the problem
// while its file is applied: what they changed stays.
func TestOpenBehindTheLog(t *testing.T) {
	w := newWorld(t)
	target, _ := url.Parse(w.url)
	lag := &lagging{gets: map[string][]byte{}, queries: map[string][]byte{}, api: httputil.NewSingleHostReverseProxy(target)}
	srv := httptest.NewServer(lag)
	t.Cleanup(srv.Close)
	w.desk.Data = as(srv.URL, deskClaims)

	if _, err := w.open(opener, problemFile("maps"), false); err != nil {
		t.Fatal(err)
	}
	lag.gets["problems/maps"] = nil
	if o, err := w.open(opener, problemFile("maps"), false); err != nil || o.New || o.Changed != nil {
		t.Errorf("again, with the problem not showing yet: %+v, %v", o, err)
	}
	doc, err := w.desk.Data.Get(context.Background(), "problems/maps")
	if err != nil {
		t.Fatal(err)
	}
	old := w.snapshot("problems/maps", doc.Version)
	w.write(opener, update("problems/maps", map[string]any{"members": []any{"alice"}, "budget": 5}))
	lag.gets["problems/maps"] = old
	file := strings.Replace(problemFile("maps"), "Better maps", "The best maps", 1)
	if o, err := w.open(opener, file, false); err != nil || !reflect.DeepEqual(o.Changed, []string{"title", "budget"}) {
		t.Errorf("a change on top of one not showing yet: %+v, %v", o, err)
	}
	if p := w.get("problems/maps"); p["title"] != "The best maps" || p["budget"] != 2e6 || !reflect.DeepEqual(p["members"], []any{"alice"}) {
		t.Errorf("the problem is %v", p)
	}
	if lag.served != 2 {
		t.Errorf("served %d old answers, want 2", lag.served)
	}
}

// A read or a write the Data API can't serve is an error, not a guess, and
// the problem shows before the desk answers.
func TestOpenWithTheDataAPIDown(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	down := &tap{refuse: func(r *http.Request, _ []byte) bool {
		return r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "problems/maps")
	}}
	if o, err := w.through(down).Open(ctx, as(w.url, opener), "nora", problemFile("maps"), false); status(err) != http.StatusServiceUnavailable || !reflect.DeepEqual(o, Opened{}) {
		t.Errorf("the problem can't be read: %+v, %v", o, err)
	}
	cl := as(w.url, opener)
	cl.HTTP = &http.Client{Transport: &tap{refuse: func(_ *http.Request, body []byte) bool { return bytes.Contains(body, []byte("problems/maps")) }}}
	if o, err := w.desk.Open(ctx, cl, "nora", problemFile("maps"), false); status(err) != http.StatusServiceUnavailable || !reflect.DeepEqual(o, Opened{}) {
		t.Errorf("the problem can't be written: %+v, %v", o, err)
	}
	seen := &tap{}
	if _, err := w.through(seen).Open(ctx, as(w.url, opener), "nora", problemFile("maps"), false); err != nil {
		t.Fatal(err)
	}
	if last := seen.sent[len(seen.sent)-1]; !strings.Contains(last, "problems/maps?minVersion=") {
		t.Errorf("the desk answered before the problem showed: %v", seen.sent)
	}
}
