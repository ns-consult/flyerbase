package checker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/desk"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// codex is an agent of bob's, on a model whose family is known.
var codex = desk.Assistant{Agent: "client:codex:bob", Model: "gpt-5.1", Person: "bob"}

// largeTest is a test that fakeDouble doesn't know the inputs of.
const largeTest = "package calc\n\nimport \"testing\"\n\nfunc TestLarge(t *testing.T) {\n\tif got := Double(1000); got != 2000 {\n\t\tt.Fatalf(\"Double(1000) = %d, want 2000\", got)\n\t}\n}\n"

// readWorld is cardsWorld with p1's tests locked by its rules, so that agents read
// its changes, and its work collecting on beta.
func readWorld(t *testing.T) (*world, *specs) {
	t.Helper()
	w, s := cardsWorld(t)
	w.write(olivia, update("problems/p1", map[string]any{"lockAfterAttacks": 2}))
	w.collects()
	w.advance(time.Hour)
	return w, s
}

// withLarge is the spec of a task that ready made with TestLarge added, whose
// source this is, and every locked test that it names.
func withLarge(task, source string) (string, map[string]string) {
	body := strings.Replace(specBody(task, ""), "    mustPass:\n", "    - path: calc/large_test.go\n      source: tests/large_test.go\n      sha256: "+sha(source)+"\n    mustPass:\n", 1)
	return strings.Replace(body, "[TestDouble]", "[TestDouble, TestLarge]", 1), map[string]string{"tests/double_test.go": lockedTest, "tests/large_test.go": source}
}

// objects has codex object to a hand-in with TestLarge, and returns the version of
// its task's tests that this makes.
func (w *world) objects(handin, task, source string) string {
	w.t.Helper()
	f := desk.Found{Says: "It only knows a few numbers.", Objects: true}
	f.Spec, f.Files = withLarge(task, source)
	r, err := (&desk.Desk{Data: as(w.url, deskToken), Now: w.now}).Read(context.Background(), codex, "p1", handin, f)
	if err != nil || r.Test == nil {
		w.t.Fatalf("codex objects to %s: %+v, %v", handin, r, err)
	}
	return r.Test.Spec
}

// found is what stands beside a hand-in that passed.
func (w *world) found(handin string) []desk.Reading {
	w.t.Helper()
	cs, err := (&desk.Desk{Data: as(w.url, deskToken), Now: w.now}).Changes(context.Background(), as(w.url, olivia), desk.Caller{Person: "olivia"}, "p1")
	if err != nil {
		w.t.Fatal(err)
	}
	for _, c := range cs.Changes {
		if c.Handin == handin {
			return c.Readings
		}
	}
	w.t.Fatalf("%s isn't among the changes %+v", handin, cs.Changes)
	return nil
}

// Tests that an agent brings with its objection run on the change that it objects
// to, on the commit that this passed on: the problem's branch has the change by
// then. What came of them stands beside the objection.
func TestCheckerTriesTestsOnAChange(t *testing.T) {
	w, s := readWorld(t)
	w.work(3, "calc/double.go", fakeDouble)
	w.work(4, "calc/double.go", rightDouble)
	w.build("ht3")
	w.merged(1)
	w.tasksAre("open done open")

	shown, passes := w.objects("ht3", "t3", largeTest), w.objects("ht4", "t4", largeTest)
	w.cards(2)
	for _, c := range []struct {
		handin, spec string
		fails        bool
		result       string
	}{{"ht3", shown, true, desk.TestsShow}, {"ht4", passes, false, desk.TestsShowNothing}} {
		i := slices.IndexFunc(s.jobs, func(j SpecJob) bool { return j.Against != nil && j.Against.Name == c.handin })
		if i < 0 {
			t.Fatalf("nothing ran against %s", c.handin)
		}
		did, j := w.did(c.handin), s.jobs[i]
		patch := git(t, w.remote, "diff", "--binary", "--full-index", "--no-color", "--no-ext-diff", "--no-textconv", "--no-renames", did.Base, did.Head) + "\n"
		if j.Base != did.Base || string(j.Against.Patch) != patch || j.Repo != w.worker.Repo.Dir {
			t.Fatalf("against %s it ran on %s, with the patch\n%s\nwant %s, with\n%s", c.handin, j.Base, j.Against.Patch, did.Base, patch)
		}
		cards := w.cardsOn(c.spec)
		if len(cards) != 1 || cards[0].Lockable != c.fails || cards[0].Against == nil {
			t.Fatalf("against %s: the cards %+v", c.handin, cards)
		}
		on := cards[0].Against
		if on.Handin != c.handin || on.Patch != sha(patch) || on.Fails != c.fails {
			t.Fatalf("its card says %+v", on)
		}
		r := w.found(c.handin)
		if len(r) != 1 || r[0].Test.Spec != c.spec || r[0].Test.Result != c.result {
			t.Fatalf("beside %s stands %+v", c.handin, r)
		}
		var want []problems.PackageTests
		detail := "passes its tests"
		if c.fails {
			want, detail = []problems.PackageTests{{Package: "./calc", Tests: []string{"TestLarge"}}}, "./calc TestLarge"
		}
		if got := r[0].Test; fmt.Sprint(got.Tests) != fmt.Sprint(want) || !strings.Contains(got.Detail, detail) {
			t.Fatalf("beside %s stands %+v, want tests %v and %q", c.handin, got, want, detail)
		}
	}
	w.cards(0)
}

// Such tests don't wait for the other cards, of which each can take twenty runs: they go
// before the next run of the one that the checker is on. What they say comes soon, and a
// hand-in that comes in meanwhile has its verdict even before that.
func TestObjectionsGoBetweenRuns(t *testing.T) {
	w, s := readWorld(t)
	w.write(olivia, create("tasks/t5", map[string]any{"problem": "p1", "title": "Double, as t5", "contentHash": sha("t5"), "status": "open", "createdAt": w.stamp(7)}))
	w.spec("t5", "s5", specBody("t5", ""))
	w.tracked()
	w.work(3, "calc/double.go", fakeDouble)
	w.work(4, "calc/double.go", fakeDouble)
	w.attack(reviewer, "s2", map[string]string{"plus-one": wrongDouble})
	w.attack(reviewer, "s5", map[string]string{"plus-one": wrongDouble})
	pullRequest(t, w.remote, 1, rightDouble)
	ctx, stop := context.WithTimeout(context.Background(), time.Minute)
	defer stop()
	var order []string
	s.check = func(j SpecJob) (*problems.Card, error) {
		on := j.Spec.Metadata.Name
		order = append(order, on)
		j.Step(1, 2)
		switch on {
		case "t2":
			if j.Between() {
				t.Error("nothing waits, and it says that it was on something")
			}
			first, second := w.objects("ht3", "t3", largeTest), w.objects("ht4", "t4", largeTest)
			if !j.Between() || len(w.cardsOn(first)) != 1 || len(w.cardsOn(second)) != 1 {
				t.Errorf("before the card's next run, there are %d and %d cards on the tests against the changes", len(w.cardsOn(first)), len(w.cardsOn(second)))
			}
			if j.Between() {
				t.Error("it tried them twice")
			}
		case "t3":
			if got := w.on(); !strings.HasPrefix(got, "t3 card 1/2 ") {
				t.Errorf("the live feed has the checker on %q", got)
			}
			w.handin(alice, "h1", "t1", specBody("t1", sha(holdoutBody("t1"))), pr(1), 10)
			if _, err := w.reader.Get(ctx, "verdicts/h1"); !j.Between() || err == nil {
				t.Errorf("it left the hand-in for later: %v", err)
			}
			if _, err := w.reader.Get(ctx, "verdicts/h1"); err != nil || j.Between() {
				t.Errorf("before the next run of these tests, the hand-in has no verdict: %v", err)
			}
		case "t5":
			stop()
		}
		return madeUp(j), nil
	}
	w.worker.Grace = time.Minute
	w.worker.Run(ctx, time.Hour)
	if want := []string{"t2", "t3", "t4", "t5"}; !slices.Equal(order, want) {
		t.Errorf("it was on the cards of %q, want %q", order, want)
	}
}

// Tests that can't be tried now are tried again later, and the card that the checker is on
// goes on meanwhile.
func TestObjectionsAreTriedAgainLater(t *testing.T) {
	w, s := readWorld(t)
	w.work(3, "calc/double.go", fakeDouble)
	w.attack(reviewer, "s2", map[string]string{"plus-one": wrongDouble})
	ctx, stop := context.WithTimeout(context.Background(), time.Minute)
	defer stop()
	tried := 0
	s.check = func(j SpecJob) (*problems.Card, error) {
		if j.Against != nil {
			if tried++; tried == 1 {
				return nil, errors.New("no sandbox became ready")
			}
			return madeUp(j), nil
		}
		defer stop()
		spec := w.objects("ht3", "t3", largeTest)
		if !j.Between() || j.Between() || tried != 1 {
			t.Errorf("tried %d times in a row, want once", tried)
		}
		w.advance(time.Minute)
		if !j.Between() || tried != 2 || len(w.cardsOn(spec)) != 1 {
			t.Errorf("a minute later: tried %d times in all, and there are %d cards", tried, len(w.cardsOn(spec)))
		}
		return madeUp(j), nil
	}
	w.worker.Grace = time.Minute
	w.worker.Run(ctx, time.Hour)
	if n := len(w.cardsOn("s2")); n != 1 {
		t.Errorf("%d cards on the spec that the checker was on", n)
	}
}

// A checker that is told to stop finishes the one that it is on, and leaves the others to
// the next checker.
func TestObjectionsEndWithTheChecker(t *testing.T) {
	w, s := readWorld(t)
	w.work(3, "calc/double.go", fakeDouble)
	w.work(4, "calc/double.go", fakeDouble)
	first, second := w.objects("ht3", "t3", largeTest), w.objects("ht4", "t4", largeTest)
	ctx, stop := context.WithTimeout(context.Background(), time.Minute)
	defer stop()
	s.check = func(j SpecJob) (*problems.Card, error) {
		stop()
		return madeUp(j), nil
	}
	w.worker.Grace = time.Minute
	w.worker.Run(ctx, time.Hour)
	if n := s.count(); n != 1 || len(w.cardsOn(first)) != 1 || len(w.cardsOn(second)) != 0 {
		t.Errorf("%d checks, and %d and %d cards, want one of the first and none of the second", n, len(w.cardsOn(first)), len(w.cardsOn(second)))
	}
}

// A card that doesn't say what the change did is no card of a version that was
// written against one, and one that says it of another change, or where there is
// none, isn't either.
func TestCardSaysWhatTheChangeDid(t *testing.T) {
	w, s := readWorld(t)
	var log strings.Builder
	w.worker.Log = slog.New(slog.NewTextHandler(&log, nil))
	w.work(3, "calc/double.go", fakeDouble)
	spec := w.objects("ht3", "t3", largeTest)
	refuses := func(name, id string, edit func(*problems.Card)) {
		t.Helper()
		s.check = func(j SpecJob) (*problems.Card, error) {
			c := madeUp(j)
			edit(c)
			return c, nil
		}
		w.advance(2 * time.Hour) // past any wait
		log.Reset()
		w.cards(0)
		if n := len(w.cardsOn(id)); n != 0 || !strings.Contains(log.String(), "the runner's card doesn't say what the change did that the spec was written against") {
			t.Fatalf("%s: %d cards, and the log says %s", name, n, log.String())
		}
	}
	refuses("nothing", spec, func(c *problems.Card) { c.Against = nil })
	refuses("another hand-in", spec, func(c *problems.Card) { c.Against.Handin = "ht4" })
	refuses("another patch", spec, func(c *problems.Card) { c.Against.Patch = sha("another") })
	s.check = func(j SpecJob) (*problems.Card, error) { return madeUp(j), nil }
	w.advance(2 * time.Hour)
	w.cards(1)

	w.attack(reviewer, "s2", map[string]string{"plus-one": wrongDouble})
	refuses("a version that wasn't", "s2", func(c *problems.Card) { c.Against = &problems.AgainstCheck{Handin: "ht3"} })
}

// While its tests run, a change can stop counting. Then nobody waits for what
// comes of them.
func TestCheckerStopsForAChangeThatWent(t *testing.T) {
	w, s := readWorld(t)
	var log bytes.Buffer
	w.worker.Log = slog.New(slog.NewTextHandler(&log, nil))
	w.worker.Watch = 5 * time.Millisecond
	w.work(3, "calc/double.go", fakeDouble)
	spec := w.objects("ht3", "t3", largeTest)
	s.during = func(ctx context.Context, _ SpecJob) {
		if _, err := (&desk.Desk{Data: as(w.url, deskToken), Now: w.now}).Reject(ctx, as(w.url, olivia), "olivia", "p1", "ht3", "It only knows a few numbers."); err != nil {
			t.Error(err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(30 * time.Second):
			t.Error("the check went on for 30 seconds")
		}
	}
	w.cards(0)
	if s.count() != 1 || len(w.cardsOn(spec)) != 0 || !strings.Contains(log.String(), `level=INFO msg="card given up" spec=specs/`+spec+` `) || strings.Contains(log.String(), "level=WARN") {
		t.Fatalf("%d checks, the log:\n%s", s.count(), log.String())
	}
}

// Whoever agrees with an objection has the test locked that shows it: a person does
// that, and the problem's rules do it once a second agent agrees. That takes the
// change off the problem's branch, and its task goes out again: whoever has it next
// starts without the last change, and has to pass the new test too.
func TestObjectionTakesAChangeOffTheBranch(t *testing.T) {
	for name, two := range map[string]bool{"a person agrees with it": false, "a second agent does": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			takesOffTheBranch(t, two)
		})
	}
}

func takesOffTheBranch(t *testing.T, two bool) {
	w, _ := readWorld(t)
	ctx, d := context.Background(), &desk.Desk{Data: as(w.url, deskToken), Now: w.now}
	w.write(olivia, update("tasks/t1", map[string]any{"status": "closed"}))
	w.work(3, "calc/double.go", fakeDouble)
	w.work(4, "calc/half.go", halfDouble)
	w.build("ht3 ht4")
	w.merged(2)
	w.tasksAre("open done done")
	brought := w.objects("ht3", "t3", largeTest)
	w.cards(1)
	card := w.found("ht3")[0].Test.Card
	w.advance(time.Hour)
	reason := "It fails tests that an agent brought with its objection: It only knows a few numbers."
	if two {
		reason = "It fails tests that an agent brought with its objection, and another agent agrees with them: It only knows a few numbers."
		by := desk.Assistant{Agent: "client:claude-code:alice", Person: "alice", Model: "claude-opus-5-6"}
		if out, err := d.Judge(ctx, by, "p1", brought, desk.Judged{Agrees: true, Says: "Every number doubles."}); err != nil || !out.SentBack {
			t.Fatalf("judged: %+v, %v", out, err)
		}
	} else if out, err := d.Confirm(ctx, as(w.url, olivia), "olivia", "p1", []desk.Confirmation{{Card: card, CardHash: str(w.get("cards/"+card), "hash")}}, ""); err != nil ||
		len(out.TurnedDown) != 1 || out.TurnedDown[0].Handin != "ht3" {
		t.Fatalf("locked: %+v, %v", out, err)
	}
	if no := w.get("rejections/ht3"); no["reason"] != reason {
		t.Fatalf("the change is turned down as %v", no)
	}
	w.tasksAre("open open done")

	// The job builds the branch anew from what counts. Until it has, nobody starts
	// from what is there.
	cs, err := d.Changes(ctx, as(w.url, olivia), desk.Caller{Person: "olivia"}, "p1")
	if err != nil || len(cs.Changes) != 1 || cs.Changes[0].Handin != "ht4" {
		t.Fatalf("what counts is %+v, %v", cs.Changes, err)
	}
	w.merged(0)
	w.branchHas("ht3 ht4")
	if l, err := d.Next(ctx, desk.Caller{Person: "alice"}, "p1"); !errors.Is(err, desk.ErrNoTask) || !strings.Contains(err.Error(), "waits until its last change, which doesn't count any more, is off the branch") {
		t.Fatalf("alice gets %+v, %v", l, err)
	}
	w.build("ht4")
	w.merged(0)
	w.branchHas("ht4")
	w.tasksAre("open open done")
	spec, _ := withLarge("t3", largeTest)
	if l, err := d.Next(ctx, desk.Caller{Person: "alice"}, "p1"); err != nil || l.Task != "t3" || l.SpecHash != sha(spec) {
		t.Fatalf("alice gets %+v, %v", l, err)
	}

	for n, c := range map[int]struct{ body, outcome, must string }{5: {fakeDouble, "fail", "TestLarge"}, 6: {rightDouble, "pass", ""}} {
		offer(t, w.remote, n, "beta", "calc/double.go", c.body)
		onPull(t, w.remote, n, "calc/double_test.go", lockedTest)
		onPull(t, w.remote, n, "calc/large_test.go", largeTest)
		id := fmt.Sprintf("again%d", n)
		w.handin(alice, id, "t3", spec, pr(n), 40+n)
		w.once(1)
		v := w.get("verdicts/" + id)
		if _, detail := checks(t, v); v["outcome"] != c.outcome || !strings.Contains(detail[problems.GateMustPass], c.must) {
			t.Fatalf("%s is a %v: %v", id, v["outcome"], detail)
		}
	}
	w.build("ht4 again6")
	w.merged(1)
	w.tasksAre("open done done")
	w.branchHas("ht4 again6")
}

// A change is what the checker passed, also once its pull request has moved on.
// What the repository no longer has can't be tried.
func TestRepoPassed(t *testing.T) {
	ctx := context.Background()
	remote := newRemote(t, nil)
	r := &Repo{URL: repoURL, Remote: remote, Dir: filepath.Join(t.TempDir(), "mirror")}
	base, head := git(t, remote, "rev-parse", "main"), pullRequest(t, remote, 1, fakeDouble)
	patch := git(t, remote, "diff", "--binary", "--full-index", base, head) + "\n"
	git(t, remote, "config", "uploadpack.allowAnySHA1InWant", "true") // as GitHub does
	onPull(t, remote, 1, "calc/double.go", rightDouble)
	change(t, remote, "calc/other.go", "package calc\n")
	if _, err := r.Head(ctx); err != nil {
		t.Fatal(err)
	}
	at, c, err := r.passed(ctx, desk.Against{Handin: "h1", Base: base, Head: head})
	if err != nil || at != base || c == nil || c.Name != "h1" || string(c.Patch) != patch {
		t.Fatalf("on %s, %+v, %v; want %s and\n%s", at, c, err, base, patch)
	}
	none := strings.Repeat("1", 40)
	for name, x := range map[string]struct {
		a    desk.Against
		want string
	}{
		"no base":          {desk.Against{Handin: "h1", Head: head}, "the verdict on hand-in h1 doesn't say which commits passed"},
		"no head":          {desk.Against{Handin: "h1", Base: base}, "the verdict on hand-in h1 doesn't say which commits passed"},
		"a base that went": {desk.Against{Handin: "h1", Base: none, Head: head}, repoURL + " no longer has commit 111111111111 of hand-in h1"},
		"a head that went": {desk.Against{Handin: "h1", Base: base, Head: none}, repoURL + " no longer has commit 111111111111 of hand-in h1"},
	} {
		if at, c, err := r.passed(ctx, x.a); err == nil || err.Error() != x.want || at != "" || c != nil {
			t.Errorf("%s: %s, %+v, %v; want %q", name, at, c, err, x.want)
		}
	}
	r.Remote = filepath.Join(t.TempDir(), "gone")
	if _, _, err := r.passed(ctx, desk.Against{Handin: "h1", Base: base, Head: none}); err == nil || strings.Contains(err.Error(), "no longer has") {
		t.Errorf("while the repository can't be reached: %v", err)
	}
}

// In the sandbox, the change runs as each fake does, in pods of its own, and makes
// the card that the local runner does.
func TestSandboxRunsTheChange(t *testing.T) {
	ctx := context.Background()
	j := specJob(t)
	spec, files := withLarge("t1", largeTest)
	var err error
	if j.Spec, err = LoadSpec(t.TempDir(), spec, anyMap(files)); err != nil {
		t.Fatal(err)
	}
	j.Attacks = nil
	j.Against = &problems.Fake{Name: "h1", Patch: j.Fakes[0].Patch}
	j.Fakes = nil
	var steps []string
	j.Step = func(step, of int) { steps = append(steps, fmt.Sprintf("%d of %d", step, of)) }
	local, err := Local{Checker: problems.Checker{TempDir: t.TempDir()}}.SpecCheck(ctx, j)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"1 of 3", "2 of 3", "3 of 3"}; !slices.Equal(steps, want) {
		t.Errorf("the local runner tells steps %v, want %v", steps, want)
	}
	if a := local.Against; a == nil || !a.Fails || !local.Lockable || a.Handin != "h1" {
		t.Fatalf("the local card %+v", local)
	}
	p := &pods{t: t}
	card, err := (&Sandbox{Pods: p}).SpecCheck(ctx, j)
	if err != nil || !sameCard(t, card, local) {
		t.Fatalf("the sandbox's card %+v, %v", card, err)
	}
	var phases []string
	for _, pd := range p.claimed() {
		phases = append(phases, pd.phase)
	}
	if want := []string{PhaseBuild, PhaseSpec, PhaseGates, PhaseGates}; !slices.Equal(phases, want) {
		t.Fatalf("pods for %v, want %v", phases, want)
	}
}

func anyMap(files map[string]string) map[string]any {
	out := map[string]any{}
	for k, v := range files {
		out[k] = v
	}
	return out
}
