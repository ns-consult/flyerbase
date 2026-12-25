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

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ns-consult/flyerbase/internal/caller"
)

// closeAs closes a task of p1 as a person, or opens it again.
func (w *world) closeAs(person, task string, open bool) (Closed, error) {
	return w.desk.Close(context.Background(), as(w.url, caller.Claims{Sub: person}), person, "p1", task, open)
}

// The owner takes a task off the desk, and whoever has it stops there and then.
// Opened again, it goes on from where it stood, and the try that was cut short
// doesn't count against it.
func TestClose(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.write(olivia, update("problems/p1", map[string]any{"maxAttempts": 1}))
	theirs := Caller{Person: "alice", Agent: alicesClaude.Sub, Model: alicesClaude.AgentRev}
	if l := w.next(theirs); l.Task != "t1" {
		t.Fatalf("alice's agent got %s", l.Task)
	}
	w.advance(time.Minute)
	if _, err := w.desk.Heartbeat(ctx, theirs, "t1", "writing Double", 700); err != nil {
		t.Fatal(err)
	}
	w.track()

	w.advance(time.Minute)
	got, err := w.closeAs("olivia", "t1", false)
	if want := (Closed{Problem: "p1", Task: "t1", Status: "closed", Changed: true}); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("closed %+v, %v; want %+v", got, err, want)
	}
	if _, err := w.desk.Heartbeat(ctx, bob, "t3", "", 0); !errors.Is(err, ErrNotHolder) || !strings.HasSuffix(err.Error(), "nobody holds task t3") {
		t.Fatalf("a heartbeat on a task that is open: %v", err)
	}
	for _, do := range []struct {
		what string
		err  error
	}{
		{"a heartbeat", func() error { _, err := w.desk.Heartbeat(ctx, theirs, "t1", "still at it", 900); return err }()},
		{"a hand-in", func() error { _, err := w.desk.Held(ctx, theirs, "t1"); return err }()},
		{"giving it back", func() error { _, err := w.desk.Release(ctx, theirs, "t1", WhyOther, "", 0); return err }()},
	} {
		if !errors.Is(do.err, ErrNotHolder) || !strings.HasSuffix(do.err.Error(), ": the owner of its problem closed task t1, so stop working on it") {
			t.Errorf("%s after that: %v", do.what, do.err)
		}
	}
	r := releaseOf(w.waitFor(w.desk.Data, "releases", "task", "t1", 1)[0])
	if r.Reason != ReasonRevoked || r.Agent != theirs.Agent || r.Tokens != 700 || r.Why != "" || !r.At.Equal(w.now()) {
		t.Fatalf("the lease ended as %+v", r)
	}
	checkSchema(t, "releases", w.written("releases/"+r.id).Data)
	h, err := w.desk.Data.Get(ctx, holderPath("p1", "alice"))
	if err != nil || h.Data["claimed"] != float64(1) || h.Data["released"] != float64(1) {
		t.Fatalf("alice's count %v, %v", h.Data, err)
	}

	st := w.feed(&asOlivia, Caller{Person: "olivia"}, "p1", stateIs("t1", StateClosed))
	if t1 := taskIn(t, st, "t1"); t1.Holder != nil || len(t1.Attention) != 0 || t1.Tokens != 700 {
		t.Fatalf("the board has t1 as %+v", t1)
	}
	if f, _ := w.track(); f.Tasks["t1"].State != StateClosed || f.Tasks["t1"].From != StateLeased {
		t.Fatalf("the live feed has t1 as %+v", f.Tasks["t1"])
	}
	if l := w.next(theirs); l.Task != "t3" {
		t.Fatalf("the next task is %s", l.Task)
	}
	if l, err := w.desk.Next(ctx, bob, "p1"); !errors.Is(err, ErrNoTask) {
		t.Fatalf("bob got %+v, %v", l, err)
	}
	if got, err := w.closeAs("olivia", "t1", false); err != nil || got.Changed || got.Status != "closed" {
		t.Fatalf("closed once more: %+v, %v", got, err)
	}

	got, err = w.closeAs("olivia", "t1", true)
	if want := (Closed{Problem: "p1", Task: "t1", Status: "open", Changed: true}); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("opened %+v, %v; want %+v", got, err, want)
	}
	st = w.feed(&asOlivia, Caller{Person: "olivia"}, "p1", stateIs("t1", StateOpen))
	if t1 := taskIn(t, st, "t1"); len(t1.Attention) != 0 || len(t1.Attempts) != 1 || t1.Attempts[0].Outcome != ReasonRevoked {
		t.Fatalf("the board has t1 as %+v", t1)
	}
	if got, err := w.closeAs("olivia", "t1", true); err != nil || got.Changed || got.Status != "open" {
		t.Fatalf("opened once more: %+v, %v", got, err)
	}
	if l := w.next(bob); l.Task != "t1" {
		t.Fatalf("bob got %s", l.Task)
	}
}

// Only the problem's owner closes its tasks and opens them again, as themselves.
func TestWhoCloses(t *testing.T) {
	w := newWorld(t)
	w.write(olivia, update("problems/p1", map[string]any{"lockers": []any{"lena"}}))
	w.written("problems/p1")
	for _, c := range []struct{ name, person, task, want string }{
		{"an agent", "", "t1", "a person's act"},
		{"a member", "bob", "t1", "only the owner of problem p1 closes its tasks"},
		{"a locker", "lena", "t1", "only the owner of problem p1 closes its tasks"},
		{"somebody else", "mallory", "t1", "only the owner of problem p1 closes its tasks"},
		{"the owner, a task that isn't there", "olivia", "nope", "problem p1 has no task nope"},
		{"the owner, a task of their other problem", "olivia", "pt1", "problem p1 has no task pt1"},
	} {
		for _, open := range []bool{false, true} {
			got, err := w.closeAs(c.person, c.task, open)
			if err == nil || !strings.Contains(err.Error(), c.want) || !reflect.DeepEqual(got, Closed{}) || errors.Is(err, ErrNotAllowed) != (c.person != "olivia") {
				t.Errorf("%s (open %t): %+v, %v; want %q", c.name, open, got, err, c.want)
			}
		}
	}
	// The desk's own check aside, the rules let nobody else change a task.
	for _, who := range []string{"bob", "lena"} {
		if _, err := w.desk.Close(context.Background(), as(w.url, caller.Claims{Sub: who}), "olivia", "p1", "t1", false); status(err) != 403 {
			t.Errorf("with %s's token: %v", who, err)
		}
	}
	if doc := w.written("tasks/t1"); str(doc.Data, "status") != "open" {
		t.Errorf("t1 is %s", str(doc.Data, "status"))
	}
}

// Work on the main branch stays there whatever its task says, so a task whose
// work went out isn't closed. One that is only on the problem's own branch is,
// and then the next release doesn't bring it.
func TestCloseFinishedWork(t *testing.T) {
	w := newWorld(t)
	id := w.passed(w.next(alice), "https://github.com/o/r/pull/7")
	w.advance(time.Minute)
	w.write(checkerClaims, merged("t1"))
	refused := func(task string, open bool, want string) {
		t.Helper()
		if got, err := w.closeAs("olivia", task, open); err == nil || !strings.Contains(err.Error(), want) || !reflect.DeepEqual(got, Closed{}) {
			t.Fatalf("%s, open %t: %+v, %v; want %q", task, open, got, err, want)
		}
	}
	refused("t1", false, "task t1 is done, and its work is on the main branch: to take that back, revert its pull request, and close the task then")
	refused("t1", true, "task t1 is done, not closed")
	if _, err := w.closeAs("olivia", "t1", false); !errors.Is(err, ErrOver) {
		t.Fatalf("closing work on main: %v", err)
	}

	w.collects()
	w.onBeta(commitOf("b1"), []BranchChange{{Task: "t1", Handin: id, Head: commitOf("07")}})
	w.feed(&asOlivia, Caller{Person: "olivia"}, "p1", func(s Status) bool { return s.Branch == "beta" && stateIs("t1", StateMerged)(s) })
	if c := w.changes(asOlivia, "olivia"); len(c.Changes) != 1 || !c.Changes[0].OnBranch {
		t.Fatalf("a release would bring %+v", c.Changes)
	}
	if got, err := w.closeAs("olivia", "t1", false); err != nil || !got.Changed {
		t.Fatalf("closing what is on beta: %+v, %v", got, err)
	}
	if c := w.changes(asOlivia, "olivia"); len(c.Changes) != 0 {
		t.Fatalf("with t1 closed, a release would bring %+v", c.Changes)
	}
	if ps, err := w.desk.Collected(context.Background(), "p1", time.Time{}); err != nil || len(ps) != 0 {
		t.Fatalf("the checker follows %+v, %v", ps, err)
	}
	// It passed all the same, so once open again it waits for the branch.
	if got, err := w.closeAs("olivia", "t1", true); err != nil || !got.Changed {
		t.Fatalf("opening it again: %+v, %v", got, err)
	}
	if c := w.changes(asOlivia, "olivia"); len(c.Changes) != 1 || c.Changes[0].Handin != id {
		t.Fatalf("with t1 open again, a release would bring %+v", c.Changes)
	}

	w.write(checkerClaims, update("tasks/t1", map[string]any{"status": "done", "released": commitOf("e1"), "releasedAt": stamp(w.now())}))
	w.feed(&asOlivia, Caller{Person: "olivia"}, "p1", func(s Status) bool { return taskIn(t, s, "t1").Released != nil })
	refused("t1", false, "and its work is on the main branch")
}

// A lease that outlives the closing ends with the next sweep: the desk couldn't
// end it, or somebody took the task at the same moment. The leases on open tasks
// stay.
func TestSweepEndsLeasesOnClosedTasks(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.next(alice)
	w.next(bob)
	w.write(olivia, update("tasks/t1", map[string]any{"status": "closed"}))
	w.feed(&asOlivia, Caller{Person: "olivia"}, "p1", stateIs("t1", StateClosed))
	w.waitFor(w.desk.Data, "leases", "problem", "p1", 2)
	if n, err := w.desk.SweepAll(ctx); err != nil || n != 1 {
		t.Fatalf("a sweep ended %d leases, %v", n, err)
	}
	if r := releaseOf(w.waitFor(w.desk.Data, "releases", "problem", "p1", 1)[0]); r.Task != "t1" || r.Holder != "alice" || r.Reason != ReasonRevoked {
		t.Fatalf("swept %+v", r)
	}
	if _, err := w.desk.Heartbeat(ctx, bob, "t3", "", 0); err != nil {
		t.Fatalf("bob's heartbeat: %v", err)
	}
	w.waitFor(w.desk.Data, "leases", "problem", "p1", 1)
	if n, err := w.desk.Sweep(ctx, "p1"); err != nil || n != 0 {
		t.Fatalf("the next sweep ended %d leases, %v", n, err)
	}
}

// Closing goes by the log where the projection is behind it: a lease whose holder
// has just been heard from ends, and a task that went out meanwhile isn't closed.
func TestCloseBehindTheLog(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	target, _ := url.Parse(w.url)
	lag := &lagging{gets: map[string][]byte{}, queries: map[string][]byte{}, api: httputil.NewSingleHostReverseProxy(target)}
	srv := httptest.NewServer(lag)
	t.Cleanup(srv.Close)
	w.desk.Data = as(srv.URL, deskClaims)

	l := w.next(alice)
	claimed, t1, t3 := w.snapshot("leases/t1", l.version), w.snapshot("tasks/t1", 0), w.snapshot("tasks/t3", 0)
	w.advance(time.Minute)
	if _, err := w.desk.Heartbeat(ctx, alice, "t1", "on it", 0); err != nil {
		t.Fatal(err)
	}
	w.write(olivia, update("tasks/t1", map[string]any{"title": "Task one"}))
	w.write(checkerClaims, merged("t3"))
	lag.gets["leases/t1"], lag.queries["tasks/t1"], lag.queries["tasks/t3"] = claimed, t1, t3
	if got, err := w.closeAs("olivia", "t1", false); err != nil || !got.Changed {
		t.Fatalf("closed %+v, %v", got, err)
	}
	if r := releaseOf(w.waitFor(w.desk.Data, "releases", "task", "t1", 1)[0]); r.Reason != ReasonRevoked {
		t.Fatalf("the lease ended as %+v", r)
	}
	if got, err := w.closeAs("olivia", "t3", false); !errors.Is(err, ErrOver) {
		t.Fatalf("a task that was done meanwhile: %+v, %v", got, err)
	}
	if lag.served != 1 || len(lag.queries) != 2 {
		t.Fatalf("served %d old copies, want the lease alone; not served: %v", lag.served, keys(lag.queries))
	}
	clear(lag.queries)

	// The desk answers once the projection shows it, or says that it can't tell.
	looks := 0
	cut := w.through(&tap{refuse: func(_ *http.Request, body []byte) bool {
		if !bytes.Contains(body, []byte(`"consistency":"strong"`)) {
			return false
		}
		looks++
		return looks > 1
	}})
	if got, err := cut.Close(ctx, as(w.url, asOlivia), "olivia", "p1", "t2", false); status(err) != http.StatusServiceUnavailable || !got.Changed || looks != 2 {
		t.Fatalf("closed before it showed, after %d looks: %+v, %v", looks, got, err)
	}

	// Its holder may hear of it from an old copy too, on which the lease has run
	// out besides.
	w.waitFor(w.desk.Data, "leases", "problem", "p1", 0)
	w.advance(DefaultLease)
	lag.gets["leases/t1"] = claimed
	if _, err := w.desk.Heartbeat(ctx, alice, "t1", "", 0); !errors.Is(err, ErrNotHolder) || !strings.HasSuffix(err.Error(), "closed task t1, so stop working on it") || lag.served != 2 {
		t.Fatalf("a heartbeat after %d old copies: %v", lag.served, err)
	}
}

// A person closes a task at the desk's endpoint; an agent isn't offered it, not
// even the owner's own.
func TestMCPClose(t *testing.T) {
	w := newWorld(t)
	url := w.mcpURL()
	person, in := connect(t, url, &caller.Claims{Sub: "olivia"}), CloseIn{Problem: "p1", Task: "t1"}
	list, err := person.ListTools(context.Background(), nil)
	if err != nil || !slices.ContainsFunc(list.Tools, func(tl *mcp.Tool) bool {
		return tl.Name == ToolClose && (tl.Annotations == nil || !tl.Annotations.ReadOnlyHint)
	}) {
		t.Fatalf("a person's tools %+v, %v", list, err)
	}
	// TestMCPToolList holds that an agent's list doesn't have it.
	mine := own{"claude-code", "olivia", "claude-opus-5-6"}.claims()
	if res, err := connect(t, url, &mine).CallTool(context.Background(), &mcp.CallToolParams{Name: ToolClose, Arguments: in}); err == nil && !res.IsError {
		t.Fatal("an agent called desk_close")
	}
	refused(t, person, ToolClose, CloseIn{Problem: "p1", Task: "nope"}, "has no task nope")
	var got Closed
	must(t, person, ToolClose, in, &got)
	if want := (Closed{Problem: "p1", Task: "t1", Status: "closed", Changed: true}); !reflect.DeepEqual(got, want) {
		t.Fatalf("closed %+v", got)
	}
	in.Open = true
	must(t, person, ToolClose, in, &got)
	if got.Status != "open" || !got.Changed {
		t.Fatalf("opened %+v", got)
	}
}

// The board follows a task that was closed, and one that is open again, whether
// anybody had it or not.
func TestCloseMovesTheBoard(t *testing.T) {
	w := newWorld(t)
	var told []string
	w.desk.Moved = func(id string) { told = append(told, id) }
	for _, c := range []struct {
		what, person string
		open         bool
		want         []string
	}{
		{"closed", "olivia", false, []string{"p1"}},
		{"closed once more", "olivia", false, nil},
		{"open again", "olivia", true, []string{"p1"}},
		{"not theirs to close", "bob", false, nil},
	} {
		told = nil
		if _, err := w.closeAs(c.person, "t2", c.open); (err == nil) != (c.person == "olivia") {
			t.Fatalf("%s: %v", c.what, err)
		}
		if !slices.Equal(told, c.want) {
			t.Errorf("%s: told %q, want %q", c.what, told, c.want)
		}
	}
}
