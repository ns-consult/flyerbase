package desk

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/problems"
	"github.com/ns-consult/flyerbase/internal/query"
)

// live reads a problem's live feed and its version once the projection
// shows everything written so far. A problem with no feed yet has version 0.
func (w *world) live(problem string) (Feed, uint64) {
	w.t.Helper()
	docs, err := w.desk.Data.QueryLatest(context.Background(), query.Query{Collection: "feeds",
		Where: []query.Filter{{Field: "problem", Op: "==", Value: problem}}})
	if err != nil || len(docs) > 1 {
		w.t.Fatalf("%d live feeds of %s, %v", len(docs), problem, err)
	}
	if len(docs) == 0 {
		return Feed{}, 0
	}
	checkSchema(w.t, "feeds", docs[0].Data)
	f, err := feedOf(docs[0])
	if err != nil || docs[0].Path != "feeds/"+problem || f.Problem != problem {
		w.t.Fatalf("%s has %+v, %v", docs[0].Path, f, err)
	}
	return f, docs[0].Version
}

// track brings p1's live feed up to date, and returns it and its version.
// It waits for nothing: what moved before the call has to show.
func (w *world) track() (Feed, uint64) {
	w.t.Helper()
	if err := w.desk.Track(context.Background(), "p1"); err != nil {
		w.t.Fatal(err)
	}
	return w.live("p1")
}

// written reads a document once the projection shows it.
func (w *world) written(path string) dataapi.Doc {
	w.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		doc, err := w.desk.Data.Get(context.Background(), path)
		if err == nil && doc.CreateTime != nil && doc.UpdateTime != nil {
			return doc
		}
		if time.Now().After(deadline) {
			w.t.Fatalf("%s: %+v, %v", path, doc, err)
		}
	}
}

// logged is when the log recorded a document.
func (w *world) logged(path string) time.Time {
	w.t.Helper()
	return *w.written(path).CreateTime
}

// A task's live feed follows it through its whole life: where it stands,
// where it was before, who moved it and when, and whether it needs a
// person. It is written only when one of those changed, and never says
// which pull request was handed in.
func TestTrack(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	byOlivia, byChecker := &Mover{Holder: "olivia", Seat: SeatPerson}, &Mover{Holder: MovedByChecker}
	cc := Caller{Person: "alice", Agent: "cc"}
	byAlices := &Mover{Holder: "alice", Agent: "cc", Seat: SeatOwn}
	byHouse := &Mover{Holder: "agent:house", Agent: "house", Seat: SeatHouse}
	byDrafter := &Mover{Holder: "agent:drafter", Agent: "drafter", Seat: SeatHouse}

	want, version := w.track()
	if len(want.Tasks) != 3 {
		t.Fatalf("the first live feed %+v", want)
	}
	for id, first := range map[string]FeedTask{
		"t1": {State: StateOpen, By: byOlivia, At: w.logged("locks/l-s-t1")},
		"t2": {State: StateNoLock, By: byDrafter, At: w.logged("specs/s-t2")}, // who drafted its spec, and when
		"t3": {State: StateOpen, By: byOlivia, At: w.logged("locks/l-s-t3")},
	} {
		first.Title = str(w.written("tasks/"+id).Data, "title")
		if got := want.Tasks[id]; first.Title == "" || !reflect.DeepEqual(got, first) {
			t.Fatalf("%s starts as %+v by %+v, want %+v by %+v", id, got, got.By, first, first.By)
		}
	}
	// moved checks that the feed was written once, that id stands as now
	// says, and that no other task changed. stays checks that nothing was
	// written.
	moved := func(step, id string, now FeedTask) {
		t.Helper()
		got, v := w.track()
		if v == version {
			t.Fatalf("%s: the live feed wasn't written", step)
		}
		got.Agents = nil // TestLiveAgents has them
		now.Title = str(w.written("tasks/"+id).Data, "title")
		want.Tasks[id], version = now, v
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: the live feed is\n%s\nwant\n%s", step, mustJSON(t, got), mustJSON(t, want))
		}
	}
	stays := func(step string) {
		t.Helper()
		if got, v := w.track(); v != version {
			t.Fatalf("%s wrote the live feed: %s", step, mustJSON(t, got))
		}
	}
	stays("nothing")
	w.write(olivia, update("tasks/t3", map[string]any{"status": "closed"}))
	moved("olivia closes t3", "t3", FeedTask{State: StateClosed, From: StateOpen, At: *w.written("tasks/t3").UpdateTime})
	closed := want.Tasks["t3"]
	w.write(olivia, update("tasks/t3", map[string]any{"title": "Triple it"}))
	moved("a new title for t3", "t3", closed) // which doesn't say that it was closed later

	l := w.next(cc)
	moved("alice's agent takes t1", "t1", FeedTask{State: StateLeased, From: StateOpen, By: byAlices, At: l.ClaimedAt})
	w.advance(time.Minute)
	if _, err := w.desk.Heartbeat(ctx, cc, "t1", "halfway", 100); err != nil {
		t.Fatal(err)
	}
	stays("a heartbeat")
	if _, err := w.desk.Release(ctx, cc, "t1", WhyOutOfTime, "", 0); err != nil {
		t.Fatal(err)
	}
	moved("it gives t1 back", "t1", FeedTask{State: StateOpen, From: StateLeased, By: byAlices, At: w.logged("releases/" + l.attemptID())})

	w.advance(time.Minute)
	l = w.next(bob)
	moved("bob takes t1", "t1", FeedTask{State: StateLeased, From: StateOpen, By: &Mover{Holder: "bob", Seat: SeatPerson}, At: l.ClaimedAt})
	h := w.handIn(asBob, bob, l, "https://github.com/acme/app/pull/7")
	moved("he hands it in", "t1", FeedTask{State: StateChecking, From: StateLeased, By: &Mover{Holder: "bob", Seat: SeatPerson}, At: w.logged("handins/" + h)})
	w.verdict(l, h, "fail")
	moved("the checker fails it", "t1", FeedTask{State: StateOpen, From: StateChecking, By: byChecker, At: w.logged("verdicts/" + h)})

	// A new version of its spec opens it again, and the checker's word on
	// the old one moves it no more.
	w.advance(time.Minute)
	old := w.next(houseCaller)
	moved("the house agent takes it", "t1", FeedTask{State: StateLeased, From: StateOpen, By: byHouse, At: old.ClaimedAt})
	late := w.handIn(house, houseCaller, old, "https://github.com/acme/app/pull/8")
	moved("it hands it in", "t1", FeedTask{State: StateChecking, From: StateLeased, By: byHouse, At: w.logged("handins/" + late)})
	v2 := specBody("p1", "t1") + "# v2\n"
	w.spec("p1", "t1", "s-t1-2", v2)
	w.lock("p1", "t1", "s-t1-2", v2, 0)
	moved("olivia locks a new version", "t1", FeedTask{State: StateOpen, From: StateChecking, By: byOlivia, At: w.logged("locks/l-s-t1-2")})
	w.verdict(old, late, "fail")
	stays("a verdict on the old version")

	w.advance(time.Minute)
	l = w.next(houseCaller)
	moved("the house agent takes it again", "t1", FeedTask{State: StateLeased, From: StateOpen, By: byHouse, At: l.ClaimedAt})
	h = w.handIn(house, houseCaller, l, "https://github.com/acme/app/pull/9")
	moved("it hands it in again", "t1", FeedTask{State: StateChecking, From: StateLeased, By: byHouse, At: w.logged("handins/" + h)})
	// Neither a later one on the old version, nor one that failed, is what
	// the checker is looking at.
	w.judged("behind", "t1", old.SpecHash, "fail", nil)
	w.judged("wrong", "t1", l.SpecHash, "fail", nil)
	w.write(asAlice, create("handins/older", map[string]any{"problem": "p1", "task": "t1", "specHash": old.SpecHash,
		"author": "alice", "patch": pubRepo + "/pull/1", "createdAt": stamp(w.now())}))
	stays("alice's hand-ins that don't count")
	w.verdict(l, h, "pass")
	moved("the checker passes it", "t1", FeedTask{State: StateVerified, From: StateChecking, By: byChecker, At: w.logged("verdicts/" + h),
		Attention: []string{NeedsMerge}})
	w.write(olivia, update("tasks/t1", map[string]any{"status": "done"}))
	moved("it merges", "t1", FeedTask{State: StateMerged, From: StateVerified, At: *w.written("tasks/t1").UpdateTime})
	merged := want.Tasks["t1"]
	w.write(olivia, update("tasks/t1", map[string]any{"title": "Double it"}))
	moved("a new title for t1", "t1", merged)

	// Needing a person is worth a write of its own.
	card := w.attacked("t2", "s-t2", specBody("p1", "t2"), bobsAssistant)
	waiting := want.Tasks["t2"]
	waiting.Attention = []string{NeedsLock}
	moved("t2 is ready to lock", "t2", waiting)
	w.confirm(asOlivia, card)
	moved("olivia locks t2", "t2", FeedTask{State: StateOpen, From: StateNoLock, By: byOlivia, At: w.logged("locks/" + lastSegment(w.lockOf("s-t2")))})

	// The house agent adds a task with its spec, and a new version of the
	// spec has the task wait for a lock anew.
	half, err := w.publish(planning, houseCaller, specBody("p1", "half"))
	if err != nil {
		t.Fatal(err)
	}
	moved("the house agent adds a task", "half", FeedTask{State: StateNoLock, By: byHouse, At: w.logged("specs/" + half.Spec)})
	better, err := w.publish(planning, houseCaller, specBody("p1", "half")+"# better\n")
	if err != nil || better.Spec == half.Spec {
		t.Fatalf("a new version of %s: %+v, %v", half.Spec, better, err)
	}
	moved("a new version of its spec", "half", FeedTask{State: StateNoLock, By: byHouse, At: w.logged("specs/" + better.Spec)})
	w.write(alicesClaude, create("specs/hers", map[string]any{"problem": "p1", "task": "half", "hash": sum("hers"), "body": "hers",
		"writer": "alice", "agent": alicesClaude.Sub, "model": alicesClaude.AgentRev}))
	moved("one that alice's agent drafted", "half", FeedTask{State: StateNoLock, At: w.logged("specs/hers"),
		By: &Mover{Holder: "alice", Agent: alicesClaude.Sub, Seat: SeatOwn}})

	// Without a spec, it waits since it was added.
	w.write(olivia, create("tasks/bare", map[string]any{"problem": "p1", "title": "Bare", "contentHash": sum("bare"),
		"status": "open", "createdAt": stamp(w.now())}))
	moved("olivia adds a task", "bare", FeedTask{State: StateNoLock, By: byOlivia, At: w.now(), Turn: TurnWriter})
	w.write(planning, create("tasks/led", map[string]any{"problem": "p1", "title": "Led", "contentHash": sum("led"),
		"status": "open", "lead": "house", "createdAt": stamp(w.now())}))
	moved("the house agent leads one", "led", FeedTask{State: StateNoLock, By: byHouse, At: w.now(), Turn: TurnWriter})

	all := mustJSON(t, want)
	for _, secret := range []string{"pull", "handins", h, late, "halfway"} {
		if strings.Contains(all, secret) {
			t.Errorf("the live feed says %q:\n%s", secret, all)
		}
	}
}

// The live feed says what the checker is on, from the checker's first word
// until it is through, and so do the status and the lock queue. The desk's
// own moves leave that alone. The checker's last word goes in the write that
// moves its task, and takes nothing else.
func TestChecking(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	say := func(on ...Checking) {
		t.Helper()
		if err := w.desk.Checking(ctx, "p1", on...); err != nil {
			t.Fatal(err)
		}
	}
	// is checks what the feed, the status and the queue say, and returns the
	// feed and its version. Last is what the checker told of last, and all is just that
	// unless it is given.
	is := func(when string, last *Checking, all ...Checking) (Feed, uint64) {
		t.Helper()
		if last != nil && all == nil {
			all = []Checking{*last}
		}
		type says struct {
			Last *Checking
			All  []Checking
		}
		f, v := w.live("p1")
		st, q := w.feed(&olivia, Caller{Person: "olivia"}, "p1", nil), w.queue(asOlivia, "olivia")
		for who, got := range map[string]says{"live feed": {f.Checking, f.Checks}, "status": {st.Checking, st.Checks}, "lock queue": {q.Checking, q.Checks}} {
			if want := (says{last, all}); !reflect.DeepEqual(got, want) {
				t.Fatalf("%s, the %s says the checker is on %s, want %s", when, who, mustJSON(t, got), mustJSON(t, want))
			}
		}
		return f, v
	}
	writes := 0
	counted := w.through(&tap{refuse: func(r *http.Request, _ []byte) bool {
		if r.URL.Path == "/v1/batch" {
			writes++
		}
		return false
	}})

	c := Checking{Task: "t2", For: ForCard, Step: 1, Steps: 3, Since: w.now(), At: w.now()}
	say(c)
	if _, v := is("with no feed to say it in", nil); v != 0 {
		t.Fatalf("it made a feed, at version %d", v)
	}
	w.track()
	is("before its first word", nil)
	say(c)
	is("on the branch", &c)
	w.advance(30 * time.Second)
	c.Step, c.At = 2, w.now()
	say(c)
	is("on the first fake", &c)
	w.next(alice)
	w.track()
	if f, _ := is("while alice takes t1", &c); f.Tasks["t1"].State != StateLeased || len(f.Tasks) != 3 {
		t.Fatalf("the live feed %s", mustJSON(t, f))
	}

	w.card(testCard("p1", "t2", specBody("p1", "t2"), true, problems.RiskHigh), "s-t2", w.now())
	if err := counted.Checked(ctx, "p1"); err != nil || writes != 1 {
		t.Fatalf("through with t2 in %d writes, %v", writes, err)
	}
	f, v := is("once it is through", nil)
	if !slices.Equal(f.Tasks["t2"].Attention, []string{NeedsLock}) || f.Tasks["t1"].State != StateLeased {
		t.Fatalf("the live feed %s", mustJSON(t, f))
	}
	if err := counted.Checked(ctx, "p1"); err != nil || writes != 1 {
		t.Fatalf("with nothing to take back and nothing moved, %d writes, %v", writes, err)
	}

	// Through with a check that couldn't run, it moved nothing.
	say(Checking{Task: "t1", For: ForHandin, Since: w.now(), At: w.now()})
	is("on a hand-in", &Checking{Task: "t1", For: ForHandin, Since: w.now(), At: w.now()})
	if err := counted.Checked(ctx, "p1"); err != nil || writes != 2 {
		t.Fatalf("through with t1 in %d writes, %v", writes, err)
	}
	if after, v2 := is("after a check that couldn't run", nil); !reflect.DeepEqual(after, f) || v2 <= v {
		t.Fatalf("the live feed %s, want %s", mustJSON(t, after), mustJSON(t, f))
	}

	// It can be on several at once.
	card := Checking{Task: "t2", For: ForCard, Step: 1, Steps: 7, Since: w.now(), At: w.now()}
	w.advance(time.Minute)
	other := Checking{Task: "t3", For: ForCard, Step: 1, Steps: 4, Since: w.now(), At: w.now()}
	handin := Checking{Task: "t1", For: ForHandin, Since: w.now().Add(time.Second), At: w.now().Add(time.Second)}
	say(handin, other, card)
	is("on two cards and a hand-in", &card, card, other, handin)
	if err := counted.Checked(ctx, "p1", handin, card); err != nil || writes != 3 {
		t.Fatalf("through with one of three in %d writes, %v", writes, err)
	}
	is("through with one of them", &card, card, handin)
	if err := counted.Checked(ctx, "p1", handin, card); err != nil || writes != 3 {
		t.Fatalf("with nothing new to say, %d writes, %v", writes, err)
	}
	if err := counted.Checked(ctx, "p1", card, handin); err != nil || writes != 4 {
		t.Fatalf("with a word on the other one, %d writes, %v", writes, err)
	}
	is("after a word on the other one", &handin, card, handin)
	say()
	is("on nothing any more", nil)

	// A checker from before Checks says the one that it told of last, and nothing else.
	if _, err := w.desk.Data.Commit(ctx, dataapi.BatchWrite{Op: "update", Path: "feeds/p1", Data: map[string]any{"checking": card}, UpdateMask: []string{"checking"}}); err != nil {
		t.Fatal(err)
	}
	old, _ := w.live("p1")
	st, q := w.feed(&olivia, Caller{Person: "olivia"}, "p1", nil), w.queue(asOlivia, "olivia")
	if want := []Checking{card}; old.Checks != nil || !reflect.DeepEqual(st.Checks, want) || !reflect.DeepEqual(q.Checks, want) {
		t.Fatalf("with an older checker the feed has %+v, the status %+v and the lock queue %+v, want none, and twice %+v", old.Checks, st.Checks, q.Checks, want)
	}
	if err := counted.Checked(ctx, "p1"); err != nil || writes != 5 {
		t.Fatalf("its word taken back in %d writes, %v", writes, err)
	}
	is("once that is through", nil)
}

// lockOf is the path of the lock on a spec.
func (w *world) lockOf(spec string) string {
	w.t.Helper()
	return w.waitFor(w.desk.Data, "locks", "spec", spec, 1)[0].Path
}

// Whoever moved a task writes its live feed after the move, so nobody's
// write may undo another's. Another desk that writes between this one's
// reads and its write makes this one work the feed out again, whether the
// feed is new or not. One that always loses gives up.
func TestTrackTwoAtOnce(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	// between runs do before each of the desk's own writes.
	between := func(do func()) *Desk {
		return w.through(&tap{refuse: func(r *http.Request, _ []byte) bool {
			if r.URL.Path == "/v1/batch" {
				do()
			}
			return false
		}})
	}
	var once sync.Once
	other := func(c Caller) func() {
		return func() {
			once.Do(func() {
				w.next(c)
				if err := w.desk.Track(ctx, "p1"); err != nil {
					t.Errorf("the other desk: %v", err)
				}
			})
		}
	}
	if err := between(other(alice)).Track(ctx, "p1"); err != nil {
		t.Fatal(err)
	}
	f, v1 := w.live("p1")
	if f.Tasks["t1"].State != StateLeased || f.Tasks["t3"].State != StateOpen {
		t.Fatalf("two that made it: %s", mustJSON(t, f))
	}

	// t1 goes back on the desk, and meanwhile bob takes t3.
	if _, err := w.desk.Release(ctx, alice, "t1", WhyTooBig, "", 0); err != nil {
		t.Fatal(err)
	}
	w.advance(time.Minute)
	once = sync.Once{}
	if err := between(func() {
		once.Do(func() {
			// Only t3's move, as a desk that hasn't seen t1's would write it.
			f, v := w.live("p1")
			f.Tasks["t3"] = FeedTask{State: StateLeased, From: StateOpen, At: w.now()}
			bw := update("feeds/p1", map[string]any{"tasks": f.Tasks})
			bw.IfVersion = &v
			w.write(deskClaims, bw)
		})
	}).Track(ctx, "p1"); err != nil {
		t.Fatal(err)
	}
	f, v2 := w.live("p1")
	if f.Tasks["t1"].State != StateOpen || f.Tasks["t1"].From != StateLeased || f.Tasks["t3"].From != StateLeased || v2 <= v1 {
		t.Fatalf("after two wrote at once: %s", mustJSON(t, f))
	}

	n := 0
	err := between(func() {
		n++
		bw := update("feeds/p1", map[string]any{"tasks": map[string]any{}})
		w.write(deskClaims, bw)
	}).Track(ctx, "p1")
	// The first of them has nothing to write until the other empties the feed.
	if err != nil || n != 0 {
		t.Fatalf("nothing moved, and it wrote %d times: %v", n, err)
	}
	w.next(bob)
	err = between(func() {
		n++
		// Another task each time: writing the same feed again changes nothing.
		w.write(deskClaims, update("feeds/p1", map[string]any{"tasks": map[string]FeedTask{
			fmt.Sprintf("x%d", n): {State: StateOpen, At: w.now()},
		}}))
	}).Track(ctx, "p1")
	if status(err) != http.StatusConflict || n != tries {
		t.Fatalf("one that always loses tried %d times: %v", n, err)
	}
}

// Everything it reads comes after one read that waits for the log, so the
// feed shows the move it was written for, however far behind the
// projection is.
func TestTrackReadsWhatIsNew(t *testing.T) {
	w := newWorld(t)
	var asked []string
	d := w.through(&tap{refuse: func(r *http.Request, body []byte) bool {
		var q struct{ Collection, Consistency string }
		_ = json.Unmarshal(body, &q)
		asked = append(asked, strings.TrimSpace(strings.TrimPrefix(r.URL.Path, "/v1/")+" "+q.Collection+" "+q.Consistency))
		return false
	}})
	if err := d.Track(context.Background(), "p1"); err != nil {
		t.Fatal(err)
	}
	if len(asked) < 3 || asked[0] != "query feeds strong" || asked[len(asked)-1] != "batch" {
		t.Fatalf("it asked for %q", asked)
	}
	for _, a := range asked[1:] {
		if strings.Contains(a, "feeds") || strings.HasSuffix(a, " "+dataapi.ConsistencyStrong) {
			t.Errorf("then it asked for %q", a)
		}
	}
}

// A live feed that can't be read or written is an error, and so is one
// for a problem that isn't there.
func TestTrackWithTheDataAPIDown(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	about := func(what string) func(*http.Request, []byte) bool {
		return func(r *http.Request, body []byte) bool {
			return strings.Contains(r.URL.Path, what) || bytes.Contains(body, []byte(what))
		}
	}
	for _, what := range []string{`"collection":"feeds"`, "documents/problems/p1", `"collection":"tasks"`, `"collection":"leases"`,
		`"collection":"releases"`, `"collection":"handins"`, `"collection":"verdicts"`, `"path":"feeds/p1"`} {
		if err := w.through(&tap{refuse: about(what)}).Track(ctx, "p1"); status(err) != http.StatusServiceUnavailable {
			t.Errorf("without %s: %v", what, err)
		}
		if f, v := w.live("p1"); v != 0 {
			t.Errorf("without %s it wrote %+v", what, f)
		}
	}
	if err := w.desk.Track(ctx, "nope"); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("a problem that isn't there: %v", err)
	}
	if f, v := w.live("nope"); v != 0 {
		t.Errorf("and it has a live feed: %+v", f)
	}
}

// The desk's timer brings every problem's live feed up to date with what
// moved a task without it. One it can't write doesn't stop the others.
func TestTrackAll(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	if err := w.desk.TrackAll(ctx); err != nil {
		t.Fatal(err)
	}
	w.write(olivia, update("tasks/t3", map[string]any{"status": "closed"}), update("tasks/pt1", map[string]any{"status": "closed"}))
	down := w.through(&tap{refuse: func(r *http.Request, _ []byte) bool { return strings.HasSuffix(r.URL.Path, "/problems/p1") }})
	err := down.TrackAll(ctx)
	if err == nil || !strings.HasPrefix(err.Error(), "problem p1: ") || strings.Contains(err.Error(), "pub") {
		t.Fatalf("with p1 down: %v", err)
	}
	if f, _ := w.live("p1"); f.Tasks["t3"].State != StateOpen {
		t.Fatalf("p1's live feed %+v", f)
	}
	if f, _ := w.live("pub"); f.Tasks["pt1"].State != StateClosed {
		t.Fatalf("pub's live feed %+v", f)
	}
	if err := w.desk.TrackAll(ctx); err != nil {
		t.Fatal(err)
	}
	if f, _ := w.live("p1"); f.Tasks["t3"].State != StateClosed {
		t.Fatalf("p1's live feed after that %+v", f)
	}
	down = w.through(&tap{refuse: func(_ *http.Request, body []byte) bool {
		return bytes.Contains(body, []byte(`"collection":"problems"`))
	}})
	if err := down.TrackAll(ctx); status(err) != http.StatusServiceUnavailable {
		t.Fatalf("with no list of problems: %v", err)
	}
}

// The desk says which problem's tasks moved each time it moved one, and
// says nothing when it didn't.
func TestMoved(t *testing.T) {
	w := attackWorld(t)
	ctx := context.Background()
	var mu sync.Mutex
	var told []string
	w.desk.Moved = func(id string) {
		mu.Lock()
		defer mu.Unlock()
		told = append(told, id)
	}
	url := w.mcpURL()
	did := func(what, want string, do func() error) {
		t.Helper()
		mu.Lock()
		told = nil
		mu.Unlock()
		if err := do(); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		mu.Lock()
		defer mu.Unlock()
		if got := strings.Join(slices.Compact(slices.Clone(told)), " "); got != want {
			t.Errorf("%s: told %q, want %q", what, got, want)
		}
	}
	next := func(c Caller, p string) func() error {
		return func() error { _, err := w.desk.Next(ctx, c, p); return err }
	}
	did("a task handed out", "p1", next(alice, "p1"))
	w.waitFor(w.desk.Data, "leases", "problem", "p1", 1)
	did("the same one again", "", next(alice, "p1"))
	did("a heartbeat", "", func() error { _, err := w.desk.Heartbeat(ctx, alice, "t1", "at it", 0); return err })
	did("one given back", "p1", func() error { _, err := w.desk.Release(ctx, alice, "t1", WhyTooBig, "", 0); return err })
	did("another problem's", "pub", next(Caller{Person: "olivia"}, "pub"))
	did("nothing left to hand out", "", func() error {
		if _, err := w.desk.Next(ctx, houseCaller, "pub"); !errors.Is(err, ErrNoTask) {
			return errors.Join(errors.New("handed out a task somebody holds"), err)
		}
		return nil
	})
	w.advance(DefaultMaxHold)
	did("a lapsed lease", "pub", func() error {
		n, err := w.desk.SweepAll(ctx)
		if n != 1 {
			return errors.Join(errors.New("released none, or too many"), err)
		}
		return err
	})
	did("no lapsed lease", "", func() error { _, err := w.desk.SweepAll(ctx); return err })

	l := w.next(bob)
	cs := connect(t, url, &bobsClaude)
	did("a hand-in", "p1", func() error {
		if text, no := call(t, connect(t, url, &asBob), ToolHandin, HandinIn{Task: l.Task, PullRequest: "https://github.com/acme/app/pull/3"}, nil); no {
			return errors.New(text)
		}
		return nil
	})
	did("a hand-in of a task somebody else holds", "", func() error {
		if _, no := call(t, cs, ToolHandin, HandinIn{Task: "t3", PullRequest: "https://github.com/acme/app/pull/3"}, nil); !no {
			return errors.New("it was taken")
		}
		return nil
	})
	w.advance(time.Minute)
	l = w.next(Caller{Person: "olivia"}) // t1, which alice gave back
	working := w.desk.Data
	w.desk.Data = w.through(&tap{refuse: func(_ *http.Request, body []byte) bool {
		return bytes.Contains(body, []byte(`"path":"releases/`+l.attemptID()))
	}}).Data
	did("a hand-in whose lease can't be ended yet", "p1", func() error {
		_, no := call(t, connect(t, url, &asOlivia), ToolHandin, HandinIn{Task: l.Task, PullRequest: "https://github.com/acme/app/pull/4"}, nil)
		if w.written("handins/" + l.attemptID()); !no {
			return errors.New("it says the lease ended")
		}
		return nil
	})
	w.desk.Data = working

	did("an attack", "p1", func() error { _, err := w.attack(bobsAssistant, "s-t4", sampleAttack()); return err })
	did("an attack that isn't its to make", "", func() error {
		if _, err := w.attack(drafterAssistant, "s-t5", sampleAttack()); err == nil {
			return errors.New("it was taken")
		}
		return nil
	})
	card := w.attacked("t5", "s-t5", specBody("p1", "t5"), bobsAssistant)
	hash := str(w.get("cards/"+card), "hash")
	lock := func() (Confirmed, error) {
		return w.desk.Confirm(ctx, as(w.url, asOlivia), "olivia", "p1", []Confirmation{{Card: card, CardHash: hash}}, "")
	}
	did("a lock", "p1", func() error { _, err := lock(); return err })
	w.waitFor(w.desk.Data, "locks", "spec", "s-t5", 1)
	did("the same lock again", "", func() error {
		out, err := lock()
		if len(out.Locks) != 0 {
			return errors.New("locked twice")
		}
		return err
	})

	publish := func(body string) func() error {
		return func() error { _, err := w.publish(planning, houseCaller, body); return err }
	}
	did("a new task", "p1", publish(specBody("p1", "half")))
	did("the same task again", "", publish(specBody("p1", "half")))
	did("a new version", "p1", publish(specBody("p1", "half")+"# v2\n"))
	did("a problem looked at", "", func() error { _, err := w.open(opener, problemFile("maps"), true); return err })

	w.verdict(l, l.attemptID(), "pass")
	w.feed(&asOlivia, Caller{Person: "olivia"}, "p1", stateIs(l.Task, StateVerified))
	reject := func() error {
		_, err := w.desk.Reject(ctx, as(w.url, asOlivia), "olivia", "p1", l.attemptID(), "it only suits the tests")
		return err
	}
	did("a hand-in turned down", "p1", reject)
	did("the same one again", "", func() error {
		if reject() == nil {
			return errors.New("turned down twice")
		}
		return nil
	})

	did("a problem opened", "maps", func() error { _, err := w.open(opener, problemFile("maps"), false); return err })
	did("the same problem again", "", func() error { _, err := w.open(opener, problemFile("maps"), false); return err })
}

// A tracker writes the live feeds of the problems that moved while the
// desk carries on. Nothing that moves before it runs is lost, and neither
// is what moves after a write failed.
func TestTracker(t *testing.T) {
	w := newWorld(t)
	var down sync.Map // what the Data API refuses, by the body's words
	seen := &tap{refuse: func(_ *http.Request, body []byte) bool {
		no := false
		down.Range(func(what, _ any) bool { no = bytes.Contains(body, []byte(what.(string))); return !no })
		return no
	}}
	d := w.through(seen)
	w.desk = d
	tr := NewTracker(d)
	// Nobody runs it yet, and the desk doesn't wait.
	w.next(alice)
	if _, err := d.Next(context.Background(), Caller{Person: "olivia"}, "pub"); err != nil {
		t.Fatal(err)
	}
	if _, v := w.live("p1"); v != 0 {
		t.Fatal("p1 has a live feed already")
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { tr.Run(ctx); close(done) }()
	shows := func(problem, task, state, holder string) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			f, _ := w.live(problem)
			if ft := f.Tasks[task]; ft.State == state && ft.By.Holder == holder {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s's live feed: %s", problem, mustJSON(t, f))
			}
		}
	}
	shows("p1", "t1", StateLeased, "alice")
	shows("pub", "pt1", StateLeased, "olivia")

	down.Store(`"path":"feeds/p1"`, true)
	if _, err := d.Release(ctx, alice, "t1", WhyTooBig, "", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Release(ctx, Caller{Person: "olivia"}, "pt1", WhyTooBig, "", 0); err != nil {
		t.Fatal(err)
	}
	shows("pub", "pt1", StateOpen, "olivia") // it carries on
	if f, _ := w.live("p1"); f.Tasks["t1"].State != StateLeased {
		t.Fatalf("p1's live feed was written: %+v", f)
	}
	down.Clear()
	w.advance(time.Minute)
	w.next(bob)
	shows("p1", "t3", StateLeased, "bob")
	shows("p1", "t1", StateOpen, "alice")

	// It looks at the problem that moved, and not at the others again.
	seen.mu.Lock()
	seen.sent = nil
	seen.mu.Unlock()
	if _, err := d.Next(ctx, houseCaller, "pub"); err != nil {
		t.Fatal(err)
	}
	shows("pub", "pt1", StateLeased, "agent:house")
	seen.mu.Lock()
	if slices.Contains(seen.sent, "GET /v1/documents/problems/p1") {
		t.Errorf("a move on pub made it look at p1: %q", seen.sent)
	}
	seen.mu.Unlock()

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("it runs on after its context ended")
	}
}

// Members, lockers and the problem's house agents read its live feed, and
// anyone reads a public problem's. Only the desk and the checker write one.
func TestLiveFeedReaders(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	if err := w.desk.TrackAll(ctx); err != nil {
		t.Fatal(err)
	}
	w.write(olivia, update("problems/p1", map[string]any{"lockers": []any{"olivia", "lena"}}))
	_, v := w.live("p1")
	for name, c := range map[string]struct {
		cl   Client
		sees bool
	}{
		"the owner":                {as(w.url, asOlivia), true},
		"a member":                 {as(w.url, asAlice), true},
		"a locker":                 {as(w.url, asLena), true},
		"the house agent":          {as(w.url, house), true},
		"a member's agent":         {as(w.url, alicesDesk), true},
		"somebody else":            {as(w.url, caller.Claims{Sub: "eve"}), false},
		"another house agent":      {as(w.url, agentClaims("stranger", "problems:read")), false},
		"nobody":                   {Client{URL: w.url}, false},
		"the checker, as a worker": {as(w.url, checkerClaims), true},
	} {
		if _, err := c.cl.Get(ctx, "feeds/p1"); (err == nil) != c.sees {
			t.Errorf("%s reads p1's live feed: %v, want %v", name, err, c.sees)
		}
		if _, err := c.cl.Get(ctx, "feeds/pub"); err != nil {
			t.Errorf("%s reads pub's live feed: %v", name, err)
		}
		if name == "the checker, as a worker" {
			continue
		}
		bw := update("feeds/p1", map[string]any{"tasks": map[string]any{}})
		bw.IfVersion = &v
		if _, err := c.cl.Commit(ctx, bw); err == nil {
			t.Errorf("%s wrote p1's live feed", name)
		}
	}
}
