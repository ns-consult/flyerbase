package desk

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// saw are the changes for tasks as they stand in is, for an approval of them.
func saw(t *testing.T, is Changes, tasks ...string) []Seen {
	t.Helper()
	var out []Seen
	for _, task := range tasks {
		i := slices.IndexFunc(is.Changes, func(c Change) bool { return c.Task == task })
		if i < 0 {
			t.Fatalf("no change for %s: %s", task, mustJSON(t, is))
		}
		out = append(out, Seen{Handin: is.Changes[i].Handin, View: is.Changes[i].View})
	}
	return out
}

// approve has olivia, who owns p1, say something about a release with changes.
func (w *world) approve(seen []Seen, takeBack bool) (Approvals, error) {
	w.t.Helper()
	return w.desk.Approve(context.Background(), as(w.url, asOlivia), "olivia", "p1", seen, takeBack)
}

// The owner approves some of what passed, in one go, and the rest waits. A change
// goes with those that it doesn't merge without. A yes can be taken back until a
// release has the change.
func TestApprove(t *testing.T) {
	w := newWorld(t)
	w.collects()
	w.lock("p1", "t2", "s-t2", specBody("p1", "t2"), 1)
	ids := map[string]string{}
	for n, task := range []string{"t1", "t2", "t3"} {
		l := w.next(alice)
		if l.Task != task {
			t.Fatalf("alice gets %s, want %s", l.Task, task)
		}
		ids[task] = w.passed(l, fmt.Sprintf("https://github.com/o/r/pull/%d", 7+n))
	}
	on := func(task string, needs ...string) BranchChange {
		return BranchChange{Task: task, Handin: ids[task], Head: passedHead, Needs: needs}
	}
	see := func() Changes { t.Helper(); return w.changes(asOlivia, "olivia") }
	needs := func(want ...Attention) {
		t.Helper()
		if got := w.feed(&asOlivia, Caller{Person: "olivia"}, "p1", nil).Attention; !sameJSON(got, slices.Clip(want)) && len(got)+len(want) > 0 {
			t.Fatalf("the board asks for\n%s\nwant\n%s", mustJSON(t, got), mustJSON(t, want))
		}
	}
	said := func() int { t.Helper(); return len(w.docs("releaseApprovals", "p1")) }

	// Until the job in the repository says that it releases what is approved, there
	// is nothing to approve, for the owner either.
	w.onBeta(commitOf("b1"), []BranchChange{on("t1"), on("t2")}, merged("t1"), merged("t2"))
	is := see()
	if is.Releases || is.CanApprove || is.Request != "" {
		t.Fatalf("before there are releases: %s", mustJSON(t, is))
	}
	needs(Attention{Reason: NeedsRelease, Detail: "2 changes passed every check and are on beta: t1, t2. No release has taken them to the main branch yet.",
		Fix: "Release what should be on the main branch. This says what each change does: flyerbase desk changes -problem p1"})
	if _, err := w.approve(saw(t, is, "t1"), false); err == nil || err.Error() !=
		"nothing in the repository takes what you approve to the main branch: the job that keeps beta up to date isn't told to. To release it, merge a pull request from there" {
		t.Fatalf("with nothing that releases it: %v", err)
	}

	w.releases = true
	w.onBeta(commitOf("b2"), []BranchChange{on("t1"), on("t2")})
	old := see()
	if !old.Releases || !old.CanApprove {
		t.Fatalf("the owner reads %s", mustJSON(t, old))
	}
	for who, c := range map[string]caller.Claims{"bob": asBob, "alice": asAlice} {
		if is := w.changes(c, who); !is.Releases || is.CanApprove {
			t.Errorf("%s reads %s", who, mustJSON(t, is))
		}
	}
	if is, err := w.desk.Changes(context.Background(), as(w.url, oliviasClaude.claims()), oliviasClaude.caller(), "p1"); err != nil || !is.Releases || is.CanApprove {
		t.Errorf("the owner's agent reads %s, %v", mustJSON(t, is), err)
	}
	needs(Attention{Reason: NeedsRelease, Detail: "2 changes passed every check and are on beta: t1, t2. They go to the main branch once the problem's owner approves them.",
		Fix: "Approve what should be on the main branch. This shows what each change does, and asks: flyerbase desk approve -problem p1 -all"})

	// t3 gets there too, and doesn't merge without t1.
	w.advance(time.Minute)
	w.onBeta(commitOf("b3"), []BranchChange{on("t1"), on("t2"), on("t3", "t1")}, merged("t3"))
	is = see()
	for name, c := range map[string]struct {
		seen []Seen
		want string
	}{
		"without what it needs":        {saw(t, is, "t3"), "the change for task t3 doesn't merge without the one for t1, which you haven't approved: approve both, or neither"},
		"also with another":            {saw(t, is, "t2", "t3"), "the change for task t3 doesn't merge without the one for t1, which you haven't approved: approve both, or neither"},
		"seen before it was on beta":   {saw(t, old, "t1", "t3"), "there is something new to see on the change for task t3 since you looked, such as what an agent says that read it. Look at it again before you approve it"},
		"unseen":                       {[]Seen{{Handin: ids["t1"]}}, "there is something new to see on the change for task t1 since you looked, such as what an agent says that read it. Look at it again before you approve it"},
		"one that isn't there":         {append(saw(t, is, "t1"), Seen{Handin: "t9-1", View: "x"}), "hand-in t9-1 doesn't wait for a release: it was released, turned down or taken off since you looked, or never passed. Look at the changes again"},
		"named by its task":            {[]Seen{{Handin: "t1", View: is.Changes[0].View}}, "hand-in t1 doesn't wait for a release: it was released, turned down or taken off since you looked, or never passed. Look at the changes again"},
		"by a path that leads to it":   {[]Seen{{Handin: "x/../" + ids["t1"], View: is.Changes[0].View}}, "hand-in x/../" + ids["t1"] + " doesn't wait for a release: it was released, turned down or taken off since you looked, or never passed. Look at the changes again"},
		"none":                         {nil, "name at least one change, by its hand-in: desk_changes lists them"},
		"more than anyone can look at": {make([]Seen, 101), "those are 101 changes, and at most 100 go at once"},
	} {
		if got, err := w.approve(c.seen, false); err == nil || err.Error() != c.want || got.Changes != nil {
			t.Errorf("%s: %s, %v; want %s", name, mustJSON(t, got), err, c.want)
		}
	}
	if n := said(); n != 0 {
		t.Fatalf("%d approvals after refusals", n)
	}

	yes := &Approved{By: "olivia", At: w.now()}
	want := Approvals{Problem: "p1", Changes: []Approval{{Task: "t1", Handin: ids["t1"], Approved: yes}, {Task: "t3", Handin: ids["t3"], Approved: yes}}}
	got, err := w.approve(append(saw(t, is, "t3", "t1"), saw(t, is, "t1")...), false)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("approved %s, %v; want %s", mustJSON(t, got), err, mustJSON(t, want))
	}
	docs := w.docs("releaseApprovals", "p1")
	if len(docs) != 2 {
		t.Fatalf("on record: %s", mustJSON(t, docs))
	}
	for _, doc := range docs {
		checkSchema(t, "release-approvals", doc.Data)
	}
	// approved says who approved each change that waits, by what everyone reads. The
	// board also says it of what is released.
	approved := func(out []string, want ...string) {
		t.Helper()
		var got, board, feed []string
		is, st := w.changes(asBob, "bob"), w.feed(&asBob, Caller{Person: "bob"}, "p1", nil)
		f, _ := w.track()
		checkSchema(t, "feeds", w.written("feeds/p1").Data)
		for _, c := range is.Changes {
			if c.Approved != nil {
				got = append(got, c.Task+" by "+c.Approved.By+strings.Join(append([]string{""}, c.Waits...), " waits for "))
			}
		}
		for _, ts := range st.Tasks {
			if ts.Approved != nil {
				board = append(board, ts.Task+" by "+ts.Approved.By)
			}
			if f.Tasks[ts.Task].Approved {
				feed = append(feed, ts.Task)
			}
		}
		if !slices.Equal(got, want) {
			t.Fatalf("approved are %q, want %q", got, want)
		}
		want = append(out, want...)
		var tasks []string
		for i, s := range want {
			want[i], _, _ = strings.Cut(s, " waits for ")
			tasks = append(tasks, strings.Fields(s)[0])
		}
		if !slices.Equal(board, want) || !slices.Equal(feed, tasks) {
			t.Fatalf("the board has %q and the live feed %q, want %q", board, feed, want)
		}
	}
	approved(nil, "t1 by olivia", "t3 by olivia")
	needs(Attention{Reason: NeedsRelease, Detail: "1 change passed every check and is on beta: t2. It goes to the main branch once the problem's owner approves it.",
		Fix: "Approve what should be on the main branch. This shows what each change does, and asks: flyerbase desk approve -problem p1 -all"})

	// Once more, it stands as it is, whatever they saw, with nothing new on record.
	w.advance(time.Minute)
	again, err := w.approve([]Seen{{Handin: ids["t1"]}, {Handin: ids["t3"]}}, false)
	if err != nil || len(again.Changes) != 2 || again.Changes[0].Approved == nil || !again.Changes[0].Approved.At.Equal(w.logged(docs[0].Path)) || said() != 2 {
		t.Fatalf("approved once more: %s, %v", mustJSON(t, again), err)
	}

	// Without t1, t3 can't go either, though its approval stands.
	got, err = w.approve([]Seen{{Handin: ids["t1"]}}, true)
	if err != nil || len(got.Changes) != 2 || got.Changes[0].Task != "t1" || got.Changes[0].Approved != nil || got.Changes[1].Task != "t3" ||
		got.Changes[1].Approved == nil || !slices.Equal(got.Changes[1].Waits, []string{"t1"}) || got.Changes[0].Waits != nil {
		t.Fatalf("with t1 taken back: %s, %v", mustJSON(t, got), err)
	}
	approved(nil, "t3 by olivia waits for t1")
	if got, err := w.approve([]Seen{{Handin: ids["t1"]}, {Handin: ids["t2"]}}, true); err != nil || said() != 3 || len(got.Changes) != 3 {
		t.Fatalf("taken back once more, with one that never was approved: %s, %v; %d on record", mustJSON(t, got), err, said())
	}
	w.advance(BranchWithin + time.Hour)
	needs(Attention{Reason: NeedsRelease, Detail: "2 changes passed every check and are on beta: t1, t2. They go to the main branch once the problem's owner approves them.",
		Fix: "Approve what should be on the main branch. This shows what each change does, and asks: flyerbase desk approve -problem p1 -all"})

	// It can be approved again, and t2 as well.
	if got, err := w.approve(saw(t, see(), "t1", "t2"), false); err != nil || len(got.Changes) != 2 {
		t.Fatalf("t1 and t2: %s, %v", mustJSON(t, got), err)
	}
	approved(nil, "t1 by olivia", "t2 by olivia", "t3 by olivia")
	needs()

	// A release takes t1. The rest waits for longer than it should.
	w.advance(time.Minute)
	w.onBeta(commitOf("b4"), []BranchChange{on("t2"), on("t3")}, released("t1", commitOf("a1"), w.now()))
	approved([]string{"t1 by olivia"}, "t2 by olivia", "t3 by olivia")
	if _, err := w.approve([]Seen{{Handin: ids["t1"]}}, true); err == nil || !strings.HasPrefix(err.Error(), "hand-in "+ids["t1"]+" doesn't wait for a release:") {
		t.Fatalf("t1 taken back once it is released: %v", err)
	}
	late := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, ts := range w.feed(&asOlivia, Caller{Person: "olivia"}, "p1", nil).Tasks {
		if ts.Approved != nil {
			late = latest(late, ts.Approved.At)
		}
	}
	w.mu.Lock()
	w.clock = late.Add(BranchWithin + 90*time.Minute)
	w.mu.Unlock()
	needs(Attention{Reason: NeedsBranch, Detail: "The branch beta doesn't keep up: t2 was approved 5 hours ago and isn't on the main branch, and t3 was approved 5 hours ago and isn't on the main branch.",
		Fix: "Look at the last runs of the job that keeps it up to date in the repository: it may have stopped."})
}

// What the owner says of one change is about that one: it doesn't go by what another
// waits for, a change that is gone holds up nothing, and a yes can be taken back
// whatever became of the rest. Whoever follows the board hears of each once.
func TestApproveOneByOne(t *testing.T) {
	w := newWorld(t)
	w.collects()
	w.releases = true
	w.lock("p1", "t2", "s-t2", specBody("p1", "t2"), 1)
	var on []BranchChange
	for n, task := range []string{"t1", "t2", "t3"} {
		on = append(on, BranchChange{Task: task, Handin: w.passed(w.next(alice), fmt.Sprintf("https://github.com/o/r/pull/%d", 7+n)), Head: passedHead})
	}
	w.onBeta(commitOf("b1"), on, merged("t1"), merged("t2"), merged("t3"))
	alone := saw(t, w.changes(asOlivia, "olivia"), "t1", "t3")
	on[2].Needs = []string{"t1"}
	w.onBeta(commitOf("b2"), on)
	if _, err := w.approve(alone, false); err == nil || !strings.HasPrefix(err.Error(), "there is something new to see on the change for task t3 since you looked") {
		t.Fatalf("approved before the owner could see that t3 doesn't merge without t1: %v", err)
	}
	told := 0
	w.desk.Moved = func(problem string) {
		if told++; problem != "p1" {
			t.Errorf("told of %s", problem)
		}
	}
	// says has the owner say something, which gives each change with a yes that stands
	// or without one, and with what it waits for.
	says := func(takeBack bool, tasks, want string) {
		t.Helper()
		w.advance(time.Second)
		was, before := told, len(w.docs("releaseApprovals", "p1"))
		got, err := w.approve(saw(t, w.changes(asOlivia, "olivia"), strings.Fields(tasks)...), takeBack)
		if err != nil {
			t.Fatal(err)
		}
		var is []string
		for _, c := range got.Changes {
			s := c.Task + map[bool]string{true: " yes", false: " no"}[c.Approved != nil]
			is = append(is, strings.Join(append([]string{s}, c.Waits...), " waits for "))
		}
		if got := strings.Join(is, ", "); got != want {
			t.Fatalf("with %s taken back, %v: %s, want %s", tasks, takeBack, got, want)
		}
		if told-was != min(len(w.docs("releaseApprovals", "p1"))-before, 1) {
			t.Fatalf("told %d times of %d records", told-was, len(w.docs("releaseApprovals", "p1"))-before)
		}
	}
	says(false, "t1 t3", "t1 yes, t3 yes")
	says(false, "t1 t3", "t1 yes, t3 yes") // again, with nothing new to tell
	says(true, "t1", "t1 no, t3 yes waits for t1")
	says(false, "t2", "t2 yes")
	says(true, "t2 t3", "t2 no, t3 no")

	// t1 is turned down, and the branch isn't built anew yet. What becomes of t3 without
	// it is for the job there to find out.
	if _, err := w.desk.Reject(context.Background(), as(w.url, asOlivia), "olivia", "p1", on[0].Handin, "Not like this."); err != nil {
		t.Fatal(err)
	}
	says(false, "t3", "t3 yes")

	// The job stops taking changes to the main branch, and a yes from before can still be
	// taken back.
	w.releases = false
	w.onBeta(commitOf("b3"), on[1:])
	if is := w.changes(asOlivia, "olivia"); is.Releases || is.CanApprove || len(is.Changes) != 2 || is.Changes[1].Approved == nil {
		t.Fatalf("with a job that doesn't release any more: %s", mustJSON(t, is))
	}
	says(true, "t3", "t3 no")
}

// Only the problem's owner approves, as themselves, and only where what passes
// collects on a branch.
func TestApproveIsTheOwners(t *testing.T) {
	w := newWorld(t)
	id := w.passed(w.next(alice), seventh)
	seen := []Seen{{Handin: id, View: "x"}}
	ctx := context.Background()
	for name, c := range map[string]struct {
		claims          caller.Claims
		person, problem string
		want            string
		allowed         bool
	}{
		"nobody":                        {caller.Claims{}, "", "p1", "not allowed: approving a release is a person's act; sign in as yourself, not as an agent", false},
		"a member":                      {asBob, "bob", "p1", "not allowed: only the owner of problem p1 approves its releases", false},
		"a problem that isn't there":    {asOlivia, "olivia", "p9", NoProblem("p9").Error(), false},
		"a problem without a branch":    {asOlivia, "olivia", "p1", "problem p1 names no branch for its finished work, so each change goes to the main branch when a person merges its pull request", true},
		"the owner in another's name":   {asOlivia, "bob", "p1", "not allowed: only the owner of problem p1 approves its releases", false},
		"another in the owner's name":   {asBob, "olivia", "p1", "problem p1 names no branch for its finished work, so each change goes to the main branch when a person merges its pull request", true},
		"the owner's agent as a person": {oliviasClaude.claims(), "", "p1", "not allowed: approving a release is a person's act; sign in as yourself, not as an agent", false},
	} {
		if got, err := w.desk.Approve(ctx, as(w.url, c.claims), c.person, c.problem, seen, false); err == nil || err.Error() != c.want || errors.Is(err, ErrNotAllowed) == c.allowed {
			t.Errorf("%s: %s, %v; want %s", name, mustJSON(t, got), err, c.want)
		}
	}

	// Whatever the desk is told, the rules go by whose credentials a request carries.
	w.collects()
	w.releases = true
	w.onBeta(commitOf("b1"), []BranchChange{{Task: "t1", Handin: id, Head: passedHead}}, merged("t1"))
	seen = saw(t, w.changes(asOlivia, "olivia"), "t1")
	for name, c := range map[string]caller.Claims{"bob": asBob, "the owner's agent": oliviasClaude.claims(), "the desk": deskClaims} {
		got, err := w.desk.Approve(ctx, as(w.url, c), "olivia", "p1", seen, false)
		if !errors.Is(err, ErrNotAllowed) || !strings.HasPrefix(err.Error(), "not allowed: only the owner of problem p1 approves its releases, and only what no release has taken yet: ") {
			t.Errorf("%s in the owner's name: %s, %v", name, mustJSON(t, got), err)
		}
	}
	if docs := w.docs("releaseApprovals", "p1"); len(docs) != 0 {
		t.Fatalf("on record: %s", mustJSON(t, docs))
	}
}

// before runs do once, when a client is about to commit something.
type before struct {
	do func()
}

func (b *before) RoundTrip(r *http.Request) (*http.Response, error) {
	if do := b.do; do != nil && r.URL.Path == "/v1/batch" {
		b.do = nil
		do()
	}
	return http.DefaultTransport.RoundTrip(r)
}

// What happens to a change between the owner's look and their yes, or right after
// it, goes before the yes.
func TestApproveMeanwhile(t *testing.T) {
	w := newWorld(t)
	w.collects()
	w.releases = true
	id1, id3 := w.passed(w.next(alice), seventh), w.passed(w.next(alice), "https://github.com/o/r/pull/8")
	both := []BranchChange{{Task: "t1", Handin: id1, Head: passedHead}, {Task: "t3", Handin: id3, Head: passedHead}}
	w.onBeta(commitOf("b1"), both, merged("t1"), merged("t3"))
	ctx := context.Background()

	// A release takes one of them while the owner presses, so neither is approved.
	olivias := as(w.url, asOlivia)
	olivias.HTTP = &http.Client{Transport: &before{do: func() {
		w.onBeta(commitOf("b2"), both[1:], released("t1", commitOf("a1"), w.now()))
	}}}
	seen := saw(t, w.changes(asOlivia, "olivia"), "t1", "t3")
	if got, err := w.desk.Approve(ctx, olivias, "olivia", "p1", seen, false); !errors.Is(err, ErrNotAllowed) || len(w.docs("releaseApprovals", "p1")) != 0 {
		t.Fatalf("with t1 released in the meantime: %s, %v; on record %s", mustJSON(t, got), err, mustJSON(t, w.docs("releaseApprovals", "p1")))
	}

	// The other one is approved, and turned down after that: it waits for no release
	// any more. The next change for the task needs an approval of its own.
	if _, err := w.approve(seen[1:], false); err != nil {
		t.Fatal(err)
	}
	if _, err := w.desk.Reject(ctx, as(w.url, asOlivia), "olivia", "p1", id3, "On second thought, it is wrong."); err != nil {
		t.Fatal(err)
	}
	if is := w.changes(asOlivia, "olivia"); len(is.Changes) != 0 {
		t.Fatalf("with t3 turned down: %s", mustJSON(t, is))
	}
	w.onBeta(commitOf("b3"), nil)
	w.waitUntilNext(t, "t3")
	w.advance(time.Minute)
	id := w.passed(w.next(alice), "https://github.com/o/r/pull/9")
	w.onBeta(commitOf("b4"), []BranchChange{{Task: "t3", Handin: id, Head: passedHead}}, merged("t3"))
	is := w.changes(asOlivia, "olivia")
	if len(is.Changes) != 1 || is.Changes[0].Handin != id || is.Changes[0].Approved != nil {
		t.Fatalf("the next change for t3: %s", mustJSON(t, is))
	}
	if _, err := w.approve(seen[1:], false); err == nil || !strings.Contains(err.Error(), "doesn't wait for a release") {
		t.Fatalf("the one that was turned down, approved again: %v", err)
	}
}

// An approval is for what the owner could see. What an agent finds after they looked
// is news, and they look again. What it finds after they approved doesn't undo that.
func TestApproveWhatWasSeen(t *testing.T) {
	w := autoWorld(t)
	w.write(olivia, dataapi.BatchWrite{Op: "update", Path: "problems/auto", Data: map[string]any{"branch": "beta"}, UpdateMask: []string{"branch"}})
	w.releases = true
	w.locked("a1", "s-a1")
	id := w.finished(asAlice, alice, "a1", seventh)
	w.holds(BranchChange{Task: "a1", Handin: id, Head: passedHead})
	w.write(checkerClaims, merged("a1"))
	ctx := context.Background()
	see := func() Changes {
		t.Helper()
		is, err := w.desk.Changes(ctx, as(w.url, asOlivia), Caller{Person: "olivia"}, "auto")
		if err != nil {
			t.Fatal(err)
		}
		return is
	}
	approve := func(is Changes) error {
		t.Helper()
		_, err := w.desk.Approve(ctx, as(w.url, asOlivia), "olivia", "auto", saw(t, is, "a1"), false)
		return err
	}
	old := see()
	w.founds(codex, id, Found{Objects: true, Says: "It doubles only what is positive."})
	if err := approve(old); err == nil || !strings.HasPrefix(err.Error(), "there is something new to see on the change for task a1 since you looked") {
		t.Fatalf("approved with an objection that the owner hasn't seen: %v", err)
	}
	if err := approve(see()); err != nil {
		t.Fatal(err)
	}
	w.founds(oliviasGemini.assistant(), id, Found{Objects: true, Says: "And only whole numbers."})
	if is := see(); len(is.Changes) != 1 || is.Changes[0].Approved == nil || len(is.Changes[0].Readings) != 2 {
		t.Fatalf("with another objection after the approval: %s", mustJSON(t, is))
	}
}

// What a view names is what there is to see of a change, and nothing else.
func TestView(t *testing.T) {
	c := Change{Task: "t1", Handin: "h1", Needs: []string{"b", "a"}, Gap: &Gap{Why: "fine", Fakes: []PassingFake{{Name: "f1"}}},
		Readings: []Reading{{Agent: "codex", Says: "Fine."}}}
	view, seen := c.view(), map[string]string{}
	for name, change := range map[string]func(*Change){
		"in another order":   func(c *Change) { c.Needs = []string{"a", "b"} },
		"on the branch":      func(c *Change) { c.OnBranch = true },
		"approved":           func(c *Change) { c.Approved = &Approved{By: "olivia"} },
		"held back":          func(c *Change) { c.Held = "It doesn't merge." },
		"NEW another commit": func(c *Change) { c.Handin = "h2" },
		"NEW needs less":     func(c *Change) { c.Needs = []string{"b"} },
		"NEW a reading": func(c *Change) {
			c.Readings = append(slices.Clone(c.Readings), Reading{Agent: "gemini", Says: "Fine."})
		},
		"NEW an objection": func(c *Change) { c.Readings = []Reading{{Agent: "codex", Objects: true, Says: "Fine."}} },
		"NEW a gap":        func(c *Change) { c.Gap = &Gap{Why: "fine", Fakes: []PassingFake{{Name: "f1"}, {Name: "f2"}}} },
		"NEW taken back":   func(c *Change) { c.TakenBack = &TakenBack{Commit: "a"} },
		"NEW and again":    func(c *Change) { c.TakenBack = &TakenBack{Commit: "b"} },
		"NEW a risky area": func(c *Change) { c.Touches = []problems.Touch{{Area: "rules", Files: []string{"a.cedar"}}} },
		"NEW another file": func(c *Change) { c.Touches = []problems.Touch{{Area: "rules", Files: []string{"b.cedar"}}} },
	} {
		changed := c
		change(&changed)
		got := changed.view()
		if strings.HasPrefix(name, "NEW ") != (got != view) {
			t.Errorf("%s: %s, and before %s", name, got, view)
		}
		if other, ok := seen[got]; ok && got != view {
			t.Errorf("%s and %s are the same: %s", name, other, got)
		}
		seen[got] = name
	}
	if slices.Compare(c.Needs, []string{"b", "a"}) != 0 {
		t.Errorf("it sorted the change's own needs: %q", c.Needs)
	}
}

// A change waits for all that it needs and that doesn't go out itself.
func TestWaits(t *testing.T) {
	yes := &Approved{By: "olivia"}
	for name, c := range map[string]struct {
		changes []Change
		want    map[string][]string
	}{
		"nothing":            {nil, map[string][]string{}},
		"none is approved":   {[]Change{{Task: "a"}, {Task: "b", Needs: []string{"a"}}}, map[string][]string{}},
		"both are":           {[]Change{{Task: "a", Approved: yes}, {Task: "b", Needs: []string{"a"}, Approved: yes}}, map[string][]string{}},
		"the other isn't":    {[]Change{{Task: "a"}, {Task: "b", Needs: []string{"a"}, Approved: yes}}, map[string][]string{"b": {"a"}}},
		"it is on main":      {[]Change{{Task: "b", Needs: []string{"a"}, Approved: yes}}, map[string][]string{}},
		"one of two":         {[]Change{{Task: "a"}, {Task: "b", Approved: yes}, {Task: "c", Needs: []string{"a", "b"}, Approved: yes}}, map[string][]string{"c": {"a"}}},
		"a chain":            {[]Change{{Task: "a"}, {Task: "b", Needs: []string{"a"}, Approved: yes}, {Task: "c", Needs: []string{"b"}, Approved: yes}}, map[string][]string{"b": {"a"}, "c": {"b"}}},
		"in the other order": {[]Change{{Task: "c", Needs: []string{"b"}, Approved: yes}, {Task: "b", Needs: []string{"a"}, Approved: yes}, {Task: "a"}}, map[string][]string{"b": {"a"}, "c": {"b"}}},
		"through both": {[]Change{{Task: "c", Needs: []string{"b", "a"}, Approved: yes}, {Task: "b", Needs: []string{"a"}, Approved: yes}, {Task: "a"}},
			map[string][]string{"b": {"a"}, "c": {"b", "a"}}},
		"one is held back": {[]Change{{Task: "a", Approved: yes, Held: "It fails."}, {Task: "b", Needs: []string{"a"}, Approved: yes}, {Task: "c", Needs: []string{"b"}, Approved: yes}, {Task: "d", Approved: yes}},
			map[string][]string{"b": {"a"}, "c": {"b"}}},
	} {
		if got := waits(c.changes); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}

// Why the job in the repository can't take an approved change to the main branch yet
// stands beside that change wherever it shows, as long as the owner's yes to it does.
func TestHeldBack(t *testing.T) {
	const why = "With only what is approved, this fails: Go tests."
	yes := &Approved{By: "olivia"}
	b := &board{branch: &Branch{Changes: []BranchChange{{Task: "t1", Handin: "t1-1", Held: why}, {Task: "t2", Handin: "t2-1"}}},
		approved: map[string]*Approved{"t1-1": yes, "t1-2": yes, "t2-1": yes}}
	for name, c := range map[string]struct{ task, handin, want string }{
		"held back": {"t1", "t1-1", why}, "another hand-in for its task": {"t1", "t1-2", ""}, "another task": {"t2", "t2-1", ""}, "not on the branch": {"t3", "t1-1", ""},
	} {
		if got := b.held(c.task, c.handin); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
	if got := (&board{}).held("t1", "t1-1"); got != "" {
		t.Errorf("without a branch: %q", got)
	}

	w := newWorld(t)
	w.collects()
	w.releases = true
	on := []BranchChange{{Task: "t1", Handin: w.passed(w.next(alice), seventh), Head: passedHead}}
	w.onBeta(commitOf("b1"), on, merged("t1"))
	shows := func(when, want string) {
		t.Helper()
		is, st := w.changes(asBob, "bob"), w.feed(&asBob, Caller{Person: "bob"}, "p1", nil)
		f, _ := w.track()
		checkSchema(t, "feeds", w.written("feeds/p1").Data)
		if len(is.Changes) != 1 || is.Changes[0].Held != want || st.Tasks[0].Task != "t1" || st.Tasks[0].Held != want || f.Tasks["t1"].Held != (want != "") {
			t.Fatalf("%s, held back for %q:\n%s\n%s\n%s", when, want, mustJSON(t, is), mustJSON(t, st.Tasks[0]), mustJSON(t, f.Tasks["t1"]))
		}
	}
	says := func(takeBack bool) {
		t.Helper()
		w.advance(time.Second)
		if _, err := w.approve(saw(t, w.changes(asOlivia, "olivia"), "t1"), takeBack); err != nil {
			t.Fatal(err)
		}
	}
	shows("not approved", "")
	says(false)
	shows("approved", "")
	on[0].Held = why
	w.onBeta(commitOf("b2"), on)
	shows("the job can't release it", why)
	says(true)
	shows("no longer approved", "")
	says(false)
	shows("approved again, before the job had a look", why)
	on[0].Held = ""
	w.onBeta(commitOf("b3"), on)
	shows("the job can release it now", "")
}

// The main branch takes back a release that brought two changes. The yes to them has had
// its turn, so both wait for a new one, and whoever gives that reads what happened.
func TestTakenBack(t *testing.T) {
	w := newWorld(t)
	w.collects()
	w.releases = true
	w.lock("p1", "t2", "s-t2", specBody("p1", "t2"), 1)
	var on []BranchChange
	for n, task := range []string{"t1", "t2"} {
		on = append(on, BranchChange{Task: task, Handin: w.passed(w.next(alice), fmt.Sprintf("https://github.com/o/r/pull/%d", 7+n)), Head: passedHead})
	}
	w.onBeta(commitOf("b1"), on, merged("t1"), merged("t2"))
	first := saw(t, w.changes(asOlivia, "olivia"), "t1", "t2")
	if _, err := w.approve(first, false); err != nil {
		t.Fatal(err)
	}
	takes := func(commit, reason string, ids ...string) {
		t.Helper()
		var writes []dataapi.BatchWrite
		for i, id := range ids {
			data := map[string]any{"problem": "p1", "task": fmt.Sprintf("t%d", i+1), "handin": id, "approved": false, "commit": commit, "createdAt": stamp(w.now())}
			if reason != "" {
				data["reason"] = reason
			}
			checkSchema(t, "release-approvals", data)
			writes = append(writes, dataapi.BatchWrite{Op: "create", Path: "releaseApprovals/" + id + "-" + commit, Data: data})
		}
		w.write(checkerClaims, writes...)
	}
	// is fails the test unless each change is approved or not, and says that a commit
	// took it back, for a reason.
	is := func(want ...string) {
		t.Helper()
		var got []string
		for _, c := range w.changes(asBob, "bob").Changes {
			s := c.Task + map[bool]string{true: " approved", false: ""}[c.Approved != nil]
			if b := c.TakenBack; b != nil {
				if doc := w.logged("releaseApprovals/" + c.Handin + "-" + b.Commit); !b.At.Equal(doc) {
					t.Errorf("%s was taken back at %s, not at %s", c.Task, b.At, doc)
				}
				s += " back by " + b.Commit[:4] + " " + b.Reason
			}
			got = append(got, strings.TrimSpace(s))
		}
		if !slices.Equal(got, want) {
			t.Fatalf("the changes are %q, want %q", got, want)
		}
	}
	is("t1 approved", "t2 approved")
	takes(commitOf("a1"), "The total was wrong.", on[0].Handin, on[1].Handin)
	is("t1 back by a1a1 The total was wrong.", "t2 back by a1a1 The total was wrong.")
	if _, err := w.approve(first, false); err == nil || !strings.HasPrefix(err.Error(), "there is something new to see on the change for task t1 since you looked") {
		t.Fatalf("approved again by who hasn't seen that it was taken back: %v", err)
	}
	w.advance(time.Second)
	if _, err := w.approve(saw(t, w.changes(asOlivia, "olivia"), "t1"), false); err != nil {
		t.Fatal(err)
	}
	is("t1 approved back by a1a1 The total was wrong.", "t2 back by a1a1 The total was wrong.")
	takes(commitOf("a2"), "", on[0].Handin)
	is("t1 back by a2a2", "t2 back by a1a1 The total was wrong.")
}

// People are offered the tool, and nobody else is.
func TestMCPApprove(t *testing.T) {
	w := newWorld(t)
	w.collects()
	w.releases = true
	id := w.passed(w.next(alice), seventh)
	w.onBeta(commitOf("b1"), []BranchChange{{Task: "t1", Handin: id, Head: passedHead}}, merged("t1"))
	url := w.mcpURL()
	person := connect(t, url, &caller.Claims{Sub: "olivia"})
	list, err := person.ListTools(context.Background(), nil)
	if err != nil || !slices.ContainsFunc(list.Tools, func(tl *mcp.Tool) bool {
		return tl.Name == ToolApprove && (tl.Annotations == nil || !tl.Annotations.ReadOnlyHint)
	}) {
		t.Fatalf("a person's tools %+v, %v", list, err)
	}
	var is Changes
	must(t, person, ToolChanges, ProblemIn{Problem: "p1"}, &is)
	yes := ApproveIn{Problem: "p1", Changes: saw(t, is, "t1")}
	// TestMCPToolList holds that an agent's list doesn't have it.
	if res, err := connect(t, url, &bobsClaude).CallTool(context.Background(), &mcp.CallToolParams{Name: ToolApprove, Arguments: yes}); err == nil && !res.IsError {
		t.Fatal("an agent called desk_approve")
	}
	refused(t, connect(t, url, &asBob), ToolApprove, yes, "not allowed: only the owner of problem p1 approves its releases")
	refused(t, person, ToolApprove, ApproveIn{Problem: "p1", Changes: []Seen{{Handin: id}}}, "there is something new to see on the change for task t1")
	var got Approvals
	must(t, person, ToolApprove, yes, &got)
	if !is.CanApprove || len(got.Changes) != 1 || got.Changes[0].Handin != id || got.Changes[0].Approved == nil || got.Changes[0].Approved.By != "olivia" {
		t.Fatalf("approved %+v of %+v", got, is)
	}
	w.advance(time.Second)
	yes.TakeBack = true
	var back Approvals
	must(t, person, ToolApprove, yes, &back)
	if len(back.Changes) != 1 || back.Changes[0].Approved != nil {
		t.Fatalf("taken back %+v", back)
	}
}
