package checker

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/desk"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// soon waits until yes is true, for as long as a check may take here.
func soon(t *testing.T, what string, yes func() bool) {
	t.Helper()
	for start := time.Now(); !yes(); time.Sleep(5 * time.Millisecond) {
		if time.Since(start) > 40*time.Second {
			t.Errorf("not after 40 seconds: %s", what)
			return
		}
	}
}

func (w *world) has(path string) bool {
	_, err := w.reader.Get(context.Background(), path)
	return err == nil
}

// With Beside, a card is made while a hand-in is checked and the other way round, and work
// that has merged is on the board meanwhile. The live feed says what is still going on.
func TestBeside(t *testing.T) {
	w, s := cardsWorld(t)
	w.tracked()
	w.write(olivia, create("tasks/t3", map[string]any{"problem": "p1", "title": "Double, a third time", "contentHash": sha("t3"),
		"status": "open", "createdAt": w.stamp(6)}))
	w.spec("t3", "s3", specBody("t3", ""))
	w.lock("t3", "s3", specBody("t3", ""))
	pullRequest(t, w.remote, 1, rightDouble)
	w.handin(alice, "h1", "t1", specBody("t1", sha(holdoutBody("t1"))), pr(1), 10)
	w.once(1)

	w.attack(reviewer, "s2", map[string]string{"plus-one": wrongDouble})
	pullRequest(t, w.remote, 2, otherRight)
	w.handin(alice, "h2", "t3", specBody("t3", ""), pr(2), 11)
	ctx, stop := context.WithTimeout(context.Background(), time.Minute)
	defer stop()
	carding, checking, merged := make(chan struct{}), make(chan struct{}), make(chan struct{})
	begun := func(what string, c chan struct{}) {
		select {
		case <-c:
		case <-ctx.Done():
			t.Errorf("it waits with %s until it is through with the other", what)
		}
	}
	s.check = func(j SpecJob) (*problems.Card, error) {
		j.Step(1, 2)
		close(carding)
		begun("the hand-in", checking)
		soon(t, "the hand-in's verdict, while the card is being made", func() bool { return w.has("verdicts/h2") })
		soon(t, "the live feed is back to the card", func() bool { return strings.HasPrefix(w.on(), "t2 card 1/2 ") })
		stop()
		return madeUp(j), nil
	}
	w.runner.before = func(Job) error {
		close(checking)
		begun("the card", carding)
		squash(t, w.remote, 1)
		close(merged)
		soon(t, "what merged is on the board, while the hand-in is being checked", func() bool { return str(w.get("tasks/t1"), "status") == "done" })
		return nil
	}
	w.worker.Beside, w.worker.Grace = true, time.Minute
	w.worker.Run(ctx, 10*time.Millisecond)
	if cards := len(w.cardsOn("s2")); cards != 1 || s.count() != 1 || w.runner.count() != 2 {
		t.Errorf("%d cards after %d spec checks, and %d hand-ins checked, want one card of one, and two", cards, s.count(), w.runner.count())
	}
	if got := w.on(); got != "" {
		t.Errorf("once it is through with all, the live feed has it on %q", got)
	}
}

// Told to stop, it goes on with the card that it is on, and with the hand-ins that come in until
// that is made. Without the time to, it leaves both to the next checker at once.
func TestBesideStops(t *testing.T) {
	for _, grace := range []time.Duration{time.Minute, 0} {
		t.Run(grace.String(), func(t *testing.T) {
			w, s := cardsWorld(t)
			w.attack(reviewer, "s2", map[string]string{"plus-one": wrongDouble})
			pullRequest(t, w.remote, 1, rightDouble)
			ctx, stop := context.WithTimeout(context.Background(), time.Minute)
			defer stop()
			s.during = func(ctx context.Context, _ SpecJob) {
				stop()
				w.handin(alice, "h1", "t1", specBody("t1", sha(holdoutBody("t1"))), pr(1), 10)
				if grace == 0 {
					<-ctx.Done()
					return
				}
				soon(t, "a verdict for the hand-in that came last", func() bool { return w.has("verdicts/h1") })
			}
			s.check = func(j SpecJob) (*problems.Card, error) { return madeUp(j), nil }
			w.worker.Beside, w.worker.Grace = true, grace
			w.worker.Run(ctx, 10*time.Millisecond)
			if cards, all := len(w.cardsOn("s2")), w.has("verdicts/h1"); cards != 1 && grace > 0 || (cards > 0 || all) && grace == 0 {
				t.Errorf("%d cards, and the hand-in has a verdict: %v", cards, all)
			}
		})
	}
}

type runnerFunc func(context.Context, Job) (Result, error)

func (f runnerFunc) Run(ctx context.Context, j Job) (Result, error) { return f(ctx, j) }

// The time that it has after it was told to stop is for all that it is on, also for a hand-in that
// it took only then.
func TestBesideStopsAll(t *testing.T) {
	w, s := cardsWorld(t)
	w.attack(reviewer, "s2", map[string]string{"plus-one": wrongDouble})
	pullRequest(t, w.remote, 1, rightDouble)
	ctx, stop := context.WithTimeout(context.Background(), time.Minute)
	defer stop()
	s.during = func(ctx context.Context, _ SpecJob) {
		stop()
		w.handin(alice, "h1", "t1", specBody("t1", sha(holdoutBody("t1"))), pr(1), 10)
		<-ctx.Done()
	}
	took := make(chan struct{})
	began := sync.OnceFunc(func() { close(took) })
	w.worker.Runner = runnerFunc(func(ctx context.Context, _ Job) (Result, error) {
		began()
		<-ctx.Done()
		return Result{}, ctx.Err()
	})
	w.worker.Beside, w.worker.Grace = true, 2*time.Second
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		w.worker.Run(ctx, 10*time.Millisecond)
	}()
	for what, c := range map[string]chan struct{}{"it has taken the hand-in": took, "it has ended": ended} {
		select {
		case <-c:
		case <-time.After(30 * time.Second):
			t.Errorf("not after 30 seconds: %s", what)
		}
	}
}

// Told to stop, it takes no other hand-in once no card is being made: the next checker waits until
// this one is through, and only that one makes the cards that wait by then.
func TestBesideTakesNoMore(t *testing.T) {
	w, s := cardsWorld(t)
	w.tracked()
	bodies := map[string]string{"t1": specBody("t1", sha(holdoutBody("t1")))}
	for i, task := range []string{"t3", "t4", "t5"} {
		bodies[task] = specBody(task, "")
		w.write(olivia, create("tasks/"+task, map[string]any{"problem": "p1", "title": "Double, once more", "contentHash": sha(task),
			"status": "open", "createdAt": w.stamp(6 + i)}))
		w.spec(task, "s"+task, bodies[task])
		w.lock(task, "s"+task, bodies[task])
	}
	w.attack(reviewer, "s2", map[string]string{"plus-one": wrongDouble})
	pullRequest(t, w.remote, 1, rightDouble)
	ctx, stop := context.WithTimeout(context.Background(), time.Minute)
	defer stop()
	taken := make(chan struct{})
	s.during = func(ctx context.Context, _ SpecJob) {
		stop()
		for i, task := range []string{"t1", "t3", "t4", "t5"} {
			w.handin(alice, fmt.Sprintf("h%d", i+1), task, bodies[task], pr(1), 10+i)
		}
		select {
		case <-taken:
		case <-ctx.Done():
			t.Error("it took no hand-in while the card was being made")
		}
	}
	s.check = func(j SpecJob) (*problems.Card, error) { return madeUp(j), nil }
	first := sync.OnceFunc(func() {
		close(taken)
		soon(t, "it is through with the card", func() bool {
			_, all := w.checks()
			return len(w.cardsOn("s2")) == 1 && !strings.Contains(all, " card ")
		})
	})
	w.runner.before = func(Job) error {
		first()
		time.Sleep(50 * time.Millisecond) // for the rest of the card's end, which nothing shows
		return nil
	}
	w.worker.Beside, w.worker.Grace = true, time.Minute
	w.worker.Run(ctx, 10*time.Millisecond)
	if !w.has("verdicts/h1") || w.has("verdicts/h4") {
		t.Errorf("the hand-in that it was on has a verdict: %v, want that. The last of those that waited then has one: %v, want none",
			w.has("verdicts/h1"), w.has("verdicts/h4"))
	}
	if got := w.on(); got != "" {
		t.Errorf("once it has ended, the live feed has it on %q", got)
	}
}

// Two cards at a time are made for two specs, and the next one that waits has its turn once either
// is through. No spec gets two. Told to stop, it goes on with both.
func TestBesideCards(t *testing.T) {
	w, s := cardsWorld(t)
	specs := []string{"s2", "s3", "s4", "s5"}
	for i, task := range []string{"t3", "t4", "t5"} {
		w.write(olivia, create("tasks/"+task, map[string]any{"problem": "p1", "title": "Double, once more", "contentHash": sha(task),
			"status": "open", "createdAt": w.stamp(6)}))
		w.advance(time.Minute)
		w.spec(task, specs[i+1], specBody(task, ""))
	}
	for _, spec := range specs {
		w.attack(reviewer, spec, map[string]string{"plus-one": wrongDouble})
	}
	ctx, stop := context.WithTimeout(context.Background(), time.Minute)
	defer stop()
	var mu sync.Mutex
	var began []string
	now, most := 0, 0
	s.check = func(j SpecJob) (*problems.Card, error) {
		mu.Lock()
		began = append(began, j.Spec.Metadata.Name)
		n := len(began)
		now++
		most = max(most, now)
		mu.Unlock()
		defer func() {
			mu.Lock()
			now--
			mu.Unlock()
		}()
		if n < 4 { // this one waits for the next one to begin
			soon(t, "one more card is being made", func() bool {
				mu.Lock()
				defer mu.Unlock()
				return len(began) > n
			})
		} else {
			stop()
		}
		return madeUp(j), nil
	}
	w.worker.Beside, w.worker.CardsAtOnce, w.worker.Grace = true, 2, time.Minute
	w.worker.Run(ctx, 10*time.Millisecond)
	if want := []string{"t2", "t3", "t4", "t5"}; !slices.Equal(began, want) || most != 2 {
		t.Errorf("it made cards for %q, up to %d at the same time, want %q, and 2", began, most, want)
	}
	for _, spec := range specs {
		if n := len(w.cardsOn(spec)); n != 1 {
			t.Errorf("%d cards on %s, want one", n, spec)
		}
	}
}

// Two hand-ins at a time are checked for two tasks, and the next one that waits has its turn once
// either is through. One for a task that it is on already waits for what comes of that. Told to
// stop, it goes on with both.
func TestBesideHandins(t *testing.T) {
	w, _ := cardsWorld(t)
	w.tracked()
	bodies := map[string]string{"t1": specBody("t1", sha(holdoutBody("t1")))}
	for i, task := range []string{"t3", "t4"} {
		bodies[task] = specBody(task, "")
		w.write(olivia, create("tasks/"+task, map[string]any{"problem": "p1", "title": "Double, once more", "contentHash": sha(task),
			"status": "open", "createdAt": w.stamp(6 + i)}))
		w.spec(task, "s"+task, bodies[task])
		w.lock(task, "s"+task, bodies[task])
	}
	handins := map[string]string{} // by the commit handed in
	for i, task := range []string{"t1", "t1", "t3", "t4"} {
		id := fmt.Sprintf("h%d", i+1)
		handins[pullRequest(t, w.remote, i+1, rightDouble)] = id
		w.handin(alice, id, task, bodies[task], pr(i+1), 10+i)
	}
	ctx, stop := context.WithTimeout(context.Background(), time.Minute)
	defer stop()
	var mu sync.Mutex
	var began []string
	has := func(id string) bool {
		mu.Lock()
		defer mu.Unlock()
		return slices.Contains(began, id)
	}
	now, most := 0, 0
	w.runner.before = func(j Job) error {
		id := handins[j.Head]
		mu.Lock()
		began = append(began, id)
		now++
		most = max(most, now)
		mu.Unlock()
		switch id {
		case "h1": // h2 came before h4, but is for the same task as this one
			soon(t, "h3 is through, and h4 is being checked beside h1", func() bool { return has("h4") })
			if has("h2") {
				t.Error("two hand-ins for one task are being checked at the same time")
			}
			soon(t, "the live feed has both", func() bool {
				_, all := w.checks()
				return strings.Contains(all, "t1 hand-in ") && strings.Contains(all, "t4 hand-in ")
			})
		case "h3":
			soon(t, "h1 is being checked beside h3", func() bool { return has("h1") })
		case "h4":
			soon(t, "h1 is through, and h2 is being checked beside h4", func() bool { return has("h2") })
			stop()
		}
		return nil
	}
	w.runner.after = func(Result) {
		mu.Lock()
		defer mu.Unlock()
		now--
	}
	w.worker.Beside, w.worker.HandinsAtOnce, w.worker.Grace = true, 2, time.Minute
	w.worker.Run(ctx, 10*time.Millisecond)
	if n := w.runner.count(); n != 4 || most != 2 {
		t.Errorf("it checked %d hand-ins (%q), up to %d at the same time, want 4, and 2", n, began, most)
	}
	for _, id := range handins {
		if !w.has("verdicts/" + id) {
			t.Errorf("%s has no verdict", id)
		}
	}
	if got := w.on(); got != "" {
		t.Errorf("once it is through with all, the live feed has it on %q", got)
	}
}

// Tests that an agent brought against a change are tried once, and don't wait for the card of
// another item. Nor do they wait for a hand-in, or a hand-in for them.
func TestBesideObjections(t *testing.T) {
	w, s := readWorld(t)
	w.work(3, "calc/double.go", fakeDouble)
	w.work(4, "calc/double.go", fakeDouble)
	ctx, stop := context.WithTimeout(context.Background(), time.Minute)
	defer stop()
	specs := []string{w.objects("ht3", "t3", largeTest), "", "s2"}
	pullRequest(t, w.remote, 1, rightDouble)
	w.handin(alice, "h1", "t1", specBody("t1", sha(holdoutBody("t1"))), pr(1), 70)
	w.runner.before = func(Job) error {
		soon(t, "a card for the tests, while the hand-in is being checked", func() bool { return s.count() > 0 })
		return nil
	}
	s.check = func(j SpecJob) (*problems.Card, error) {
		switch j.Spec.Metadata.Name {
		case "t3":
			soon(t, "a verdict for the hand-in, while the card is being made", func() bool { return w.has("verdicts/h1") })
			time.Sleep(300 * time.Millisecond) // whoever makes the cards has nothing else to do
			w.attack(reviewer, "s2", map[string]string{"plus-one": wrongDouble})
		case "t2":
			specs[1] = w.objects("ht4", "t4", largeTest)
			soon(t, "a card for the tests against the other change", func() bool { return len(w.cardsOn(specs[1])) > 0 })
			stop()
		}
		return madeUp(j), nil
	}
	w.worker.Beside, w.worker.Grace = true, time.Minute
	w.worker.Run(ctx, 10*time.Millisecond)
	for _, spec := range specs {
		if n := len(w.cardsOn(spec)); n != 1 {
			t.Errorf("%d cards on %s, want one", n, spec)
		}
	}
	if n := s.count(); n != 3 {
		t.Errorf("%d spec checks for three cards", n)
	}
}

// The live feed has all that the checker is on for its problem, what it began first coming
// first, and says which of that it told of last.
func TestCheckerSaysWhatElseItIsOn(t *testing.T) {
	w, _ := cardsWorld(t)
	w.tracked()
	ctx := t.Context()
	is := func(when, last, all string) {
		t.Helper()
		if gotLast, gotAll := w.checks(); gotLast != last || gotAll != all {
			t.Errorf("%s, the live feed has the checker on %q, and on %q in all, want %q and %q", when, gotLast, gotAll, last, all)
		}
	}
	card := w.worker.says(ctx, "p1", "t2", desk.ForCard)
	w.advance(time.Minute)
	handin := w.worker.says(ctx, "p1", "t1", desk.ForHandin)
	handin(0, 0)
	is("on a hand-in", "t1 hand-in 0/0 1 1", "t1 hand-in 0/0 1 1")
	card(1, 3)
	is("on a card too, which it began before", "t2 card 1/3 0 1", "t2 card 1/3 0 1, t1 hand-in 0/0 1 1")
	w.worker.says(ctx, "p2", "t2", desk.ForCard)(1, 9)
	w.worker.idle(ctx, "p1")
	is("after a look at an idle moment that wasn't one, and a word on another problem", "t2 card 1/3 0 1", "t2 card 1/3 0 1, t1 hand-in 0/0 1 1")
	handin(0, 0)
	w.advance(time.Minute)
	card(2, 3)
	is("further with the card", "t2 card 2/3 0 2", "t2 card 2/3 0 2, t1 hand-in 0/0 1 1")
	w.worker.checked(ctx, "p1", "t2", desk.ForCard)
	is("through with the card", "t1 hand-in 0/0 1 1", "t1 hand-in 0/0 1 1")
	w.worker.checked(ctx, "p1", "t1", desk.ForHandin)
	is("through with both", "", "")
	card(3, 3)
	w.worker.checked(ctx, "p1", "t1", desk.ForHandin)
	is("through with what it wasn't on", "t2 card 3/3 0 2", "t2 card 3/3 0 2")
}

// AtOnce is for all checks together: a hand-in's beside a spec check has a pod only once there is
// room for one more. Both say what they say alone.
func TestSandboxAtOnceForAll(t *testing.T) {
	spec, handin := specJob(t), sandboxJob(t, rightDouble, true)
	wantCard, err := (&Sandbox{Pods: &pods{t: t}}).SpecCheck(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	want, err := (&Sandbox{Pods: &pods{t: t}}).Run(t.Context(), handin)
	if err != nil {
		t.Fatal(err)
	}
	p := &pods{t: t}
	f := &few{Pods: p, ready: 100}
	s := &Sandbox{Pods: f, AtOnce: 2}
	var both sync.WaitGroup
	both.Go(func() {
		if card, err := s.SpecCheck(t.Context(), spec); err != nil || !sameCard(t, card, wantCard) {
			t.Errorf("beside a hand-in the card is %+v, %v, want %+v", card, err, wantCard)
		}
	})
	both.Go(func() {
		res, err := s.Run(t.Context(), handin)
		if err != nil || !same(t, res.Verdict, want.Verdict) || !sameReport(t, res.Hidden, want.Hidden) || res.Verdict.CoverageText() != want.Verdict.CoverageText() {
			t.Errorf("beside a spec check the hand-in has %+v, %v, want %+v", res.Verdict, err, want.Verdict)
		}
	})
	both.Wait()
	if most := f.together(); most != 2 || len(p.claimed()) != 8 {
		t.Errorf("%d pods, and up to %d at the same time, want 8 and 2", len(p.claimed()), most)
	}
}

// How much of its new code the tests run is found out beside the gates and the second run. A
// hand-in that the second run stops doesn't wait for that, and leaves no pod behind.
func TestSandboxCoversBeside(t *testing.T) {
	for name, c := range map[string]struct {
		pull   string
		passed bool
		phases []string
	}{
		"a fix":                        {knownDouble, true, []string{PhaseCoverage, PhaseGates, PhaseHoldout, PhaseRerun}},
		"one that writes its own pass": {forgedDouble, false, []string{PhaseCoverage, PhaseGates, PhaseRerun}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			j := sandboxJob(t, c.pull, true)
			alone, err := (&Sandbox{Pods: &pods{t: t}}).Run(t.Context(), j)
			if err != nil {
				t.Fatal(err)
			}
			p := &pods{t: t}
			f := &few{Pods: p, ready: 100}
			covering := make(chan struct{})
			p.holds = func(ctx context.Context, phase string) {
				until := func(what string, c <-chan struct{}) {
					select {
					case <-c:
					case <-time.After(30 * time.Second):
						t.Errorf("not after 30 seconds: %s", what)
					}
				}
				switch phase {
				case PhaseRerun:
					until("the run with coverage is at work too", covering)
				case PhaseCoverage:
					close(covering)
					if !c.passed {
						until("nobody waits for it any more", ctx.Done())
					}
				}
			}
			res, err := (&Sandbox{Pods: f, AtOnce: 2}).Run(t.Context(), j)
			if err != nil {
				t.Fatal(err)
			}
			if v := res.Verdict; v.Passed != c.passed || (v.Coverage != nil) != c.passed || !same(t, v, alone.Verdict) || v.CoverageText() != alone.Verdict.CoverageText() {
				t.Errorf("verdict %+v, want %+v", v, alone.Verdict)
			}
			var phases []string
			for _, pd := range p.claimed() {
				phases = append(phases, pd.phase)
				if !pd.released {
					t.Errorf("the pod for %s is still there", pd.phase)
				}
			}
			if slices.Sort(phases); !slices.Equal(phases, c.phases) || f.together() != 2 {
				t.Errorf("pods for %q, up to %d at the same time, want %q and 2", phases, f.together(), c.phases)
			}
		})
	}
}

// A pod's tar stream has the pack as it is, without a copy of it, whatever its length.
func TestTarJobReadsThePack(t *testing.T) {
	for _, n := range []int{0, 1, 511, 512, 513, 1 << 20} {
		pack := bytes.Repeat([]byte{7}, n)
		for _, phase := range []string{PhaseGates, PhaseBuild} {
			b, err := jobTar(request{Phase: phase}, pack, []byte("a patch"), map[string][]byte{"spec/task.yaml": []byte("a spec"), "spec/a": nil})
			if err != nil {
				t.Fatal(err)
			}
			want := []string{entryJob, entryPack, entryPatch, "spec/a", "spec/task.yaml"}
			if phase == PhaseBuild {
				want = slices.Delete(want, 2, 3)
			}
			if names, job := tarEntries(t, b); !slices.Equal(names, want) || job.Phase != phase || len(b)%512 != 0 || !bytes.Contains(b, pack) {
				t.Errorf("with a pack of %d bytes, the %s phase has %q", n, phase, names)
			}
		}
	}
	pack := make([]byte, 64<<20)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	job, size, err := tarJob(request{Phase: PhaseGates}, pack, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	n, err := io.Copy(io.Discard, job)
	runtime.ReadMemStats(&after)
	if took := after.TotalAlloc - before.TotalAlloc; err != nil || n != size || took > 8<<20 {
		t.Errorf("a stream of %d bytes, %v, took %d bytes of memory beside its pack of %d", n, err, took, len(pack))
	}
}

// Checks that run at the same time share the mirror, from its making on and while the branch
// moves.
func TestRepoFetchesAtOnce(t *testing.T) {
	remote := newRemote(t, map[int]string{1: rightDouble, 2: otherRight, 3: thirdRight})
	for range 20 {
		r := &Repo{URL: "https://github.com/ns-consult/calc", Remote: remote, Dir: filepath.Join(t.TempDir(), "mirror")}
		var all sync.WaitGroup
		for range 8 {
			all.Go(func() {
				if err := r.init(t.Context()); err != nil {
					t.Errorf("a new mirror: %v", err)
				}
			})
		}
		all.Wait()
	}
	r := &Repo{URL: "https://github.com/ns-consult/calc", Remote: remote, Dir: filepath.Join(t.TempDir(), "mirror")}
	var all sync.WaitGroup
	for n := range 5 {
		all.Go(func() {
			for range 4 {
				if head, err := r.Head(t.Context()); err != nil || len(head) != 40 {
					t.Errorf("the branch's head: %q, %v", head, err)
				}
				if base, head, err := r.Fetch(t.Context(), 1+n%3); err != nil || len(base) != 40 || len(head) != 40 {
					t.Errorf("a pull request: %q on %q, %v", head, base, err)
				}
			}
		})
		if err := os.WriteFile(filepath.Join(remote, "n.txt"), fmt.Append(nil, n), 0o600); err != nil {
			t.Fatal(err)
		}
		git(t, remote, "add", "n.txt")
		git(t, remote, "commit", "-q", "-m", fmt.Sprint("commit ", n))
	}
	all.Wait()
	head, err := r.Head(t.Context())
	if want := git(t, remote, "rev-parse", "HEAD"); err != nil || head != want {
		t.Errorf("the branch's head is %q, %v, want %q", head, err, want)
	}
}
