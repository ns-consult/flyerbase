package deskcli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ns-consult/flyerbase/internal/desk"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// writeTool gives a stand-in desk server desk_write_next. Every problem has an
// item without tests, but for a few: again has a task with a test that stubFakes
// got past, for a branch; escape and badname send a file and a wrong fix that
// can't be written; roadmap gives held-one, which publishing its tests ends the
// lease on; and drained has none.
func (w *deskWorld) writeTool(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{Name: desk.ToolWriteNext}, func(_ context.Context, req *mcp.CallToolRequest, in desk.WriteIn) (*mcp.CallToolResult, desk.WriteOut, error) {
		w.record(req, desk.ToolWriteNext, in)
		if w.write != nil {
			if err := w.write(w.count(desk.ToolWriteNext)); err != nil {
				return nil, desk.WriteOut{}, err
			}
		}
		if in.Problem == "drained" {
			return nil, desk.WriteOut{}, fmt.Errorf("%w on problem drained: 1 needs a person", desk.ErrNoItem)
		}
		return nil, w.writeOut(in.Problem, in.Files), nil
	})
}

// writeOut is the task that the stand-in desk gives to write its tests.
func (w *deskWorld) writeOut(problem string, withFiles bool) desk.WriteOut {
	out := desk.WriteOut{Lease: desk.Lease{Problem: problem, Task: "t2", Holder: "bob", For: desk.ForTests, ExpiresAt: w.clock().Add(5 * time.Minute), HoldEndsAt: w.clock().Add(2 * time.Hour)},
		Brief: "<tests-brief>\nsquare it\x1b[2J\n</tests-brief>", Then: desk.WriteThen}
	files, fakes := map[string]string{desk.SpecFile: problems.SpecToFill(problem, "t2", "Square")}, []desk.FakePatch(nil)
	switch problem {
	case "roadmap":
		out.Lease.Task = "held-one"
	case "again":
		out.Branch = "beta"
		files, fakes = map[string]string{desk.SpecFile: reviewSpec, "tests/square_test.go": reviewTest}, stubFakes
	case "escape":
		files["../../escaped_test.go"], fakes = reviewTest, stubFakes
	case "badname":
		fakes = []desk.FakePatch{{Name: "../stub", Patch: "x"}}
	}
	if withFiles {
		out.Files, out.Fakes = files, fakes
	}
	return out
}

// write takes a task that needs tests, and says what to do with the commands for
// it. With -dir, the spec file to start from is there, as are the tests and the
// wrong fixes that came with it.
func TestDeskWrite(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	config := " -config '" + w.config + "'"
	out := w.must("write", "-problem", "pilot")
	for _, want := range []string{
		"You hold task t2 of problem pilot, to write its tests. Your lease lapses at " + localTime(w.clock().Add(5*time.Minute)) + " without a heartbeat, and ends at " + localTime(w.clock().Add(2*time.Hour)) + " whatever happens.\n",
		"\nsquare it\uFFFD[2J\n", "\n" + desk.WriteThen + "\n", "\n  flyerbase desk heartbeat -task t2 -keep" + config + "\n",
		"\n  flyerbase problems pin -spec DIR/task.yaml\n", "\n  flyerbase problems spec-check -spec DIR/task.yaml -base origin/main\n",
		"\n  flyerbase desk publish -problem pilot -spec DIR/task.yaml -says 'WHAT IS NEW IN THEM'" + config + "\n",
		"\n  flyerbase desk release -task t2 -parts PARTS.yaml -note WHY" + config + "\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("write lacks %q:\n%s", want, out)
		}
	}
	if c := w.lastCall(); c.tool != desk.ToolWriteNext || c.who == "" || c.in != any(desk.WriteIn{Problem: "pilot"}) || strings.Contains(out, "Wrote ") {
		t.Errorf("without -dir, it calls %+v and prints\n%s", c, out)
	}

	fresh := filepath.Join(t.TempDir(), "t2")
	out = w.must("write", "-problem", "pilot", "-dir", fresh)
	if !strings.Contains(out, "\nWrote a spec file to fill in to "+fresh+".\n") || !strings.Contains(out, "\n  flyerbase problems pin -spec "+filepath.Join(fresh, "task.yaml")+"\n") {
		t.Errorf("a new item, with -dir:\n%s", out)
	}
	if b, err := os.ReadFile(filepath.Join(fresh, "task.yaml")); err != nil || string(b) != problems.SpecToFill("pilot", "t2", "Square") {
		t.Errorf("wrote %q, %v", b, err)
	}
	if entries, err := os.ReadDir(fresh); err != nil || len(entries) != 1 {
		t.Errorf("wrote %v, %v; want the spec file alone", entries, err)
	}

	again := filepath.Join(t.TempDir(), "again")
	spec, fakes := filepath.Join(again, "task.yaml"), filepath.Join(again, "fakes")
	out = w.must("write", "-problem", "again", "-dir", again)
	for _, want := range []string{
		"\nWrote the last spec file and its test to " + again + ", and the wrong fixes to catch to " + fakes + ".\n",
		"\n  flyerbase problems spec-check -spec " + spec + " -base origin/beta -fake " + filepath.Join(fakes, "stub.diff") + " -fake " + filepath.Join(fakes, "stub-2.diff") + "\n",
		"\n  flyerbase problems check -spec " + spec + " -base origin/beta -patch RIGHT.diff\n",
		"\n  flyerbase problems weak-spots -spec " + spec + " -base origin/beta -fix RIGHT.diff -mistakes\n",
		"\n  flyerbase desk publish -problem again -spec " + spec + " -says 'WHAT IS NEW IN THEM'" + config + "\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("tests that need another version, with -dir, lack %q:\n%s", want, out)
		}
	}
	for file, want := range map[string]string{"task.yaml": reviewSpec, "tests/square_test.go": reviewTest, "fakes/stub.diff": stubFakes[0].Patch, "fakes/stub-2.diff": stubFakes[1].Patch} {
		if b, err := os.ReadFile(filepath.Join(again, filepath.FromSlash(file))); err != nil || string(b) != want {
			t.Errorf("%s: %q, %v", file, b, err)
		}
	}

	var o desk.WriteOut
	if err := json.Unmarshal([]byte(w.must("write", "-problem", "again", "-task", "t2", "-json")), &o); err != nil || o.Lease.Task != "t2" || o.Branch != "beta" || len(o.Files) != 0 {
		t.Errorf("as JSON: %+v, %v", o, err)
	}
	if c := w.lastCall(); c.in != any(desk.WriteIn{Problem: "again", Task: "t2"}) {
		t.Errorf("told which task to do, it calls %+v", c)
	}
}

// What can't work says so, before it takes a task where it can.
func TestDeskWriteMistakes(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	used, outside := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(used, "mine"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		args    []string
		want    string
		refused bool
		calls   int
	}{
		"no problem":                 {want: "-problem is required"},
		"an argument":                {args: []string{"-problem", "pilot", "t2"}, want: `unexpected argument "t2"`},
		"a directory that is in use": {args: []string{"-problem", "pilot", "-dir", used}, want: "isn't empty"},
		"none":                       {args: []string{"-problem", "drained"}, want: "no task needs tests on problem drained: 1 needs a person", refused: true, calls: 1},
		"a test file elsewhere":      {args: []string{"-problem", "escape", "-dir", filepath.Join(outside, "a", "b")}, want: "you hold task t2, but the desk sent a test file at", calls: 1},
		"a wrong fix elsewhere":      {args: []string{"-problem", "badname", "-dir", filepath.Join(outside, "c", "d")}, want: "you hold task t2, but the desk sent a fake named", calls: 1},
	} {
		before := w.count(desk.ToolWriteNext)
		out, _, err := w.run(append([]string{"write"}, c.args...)...)
		if err == nil || !strings.Contains(err.Error(), c.want) || errors.Is(err, errDeskRefused) != c.refused || out != "" {
			t.Errorf("%s: %v, and printed %q; want %q", name, err, out, c.want)
		}
		if n := w.count(desk.ToolWriteNext) - before; n != c.calls {
			t.Errorf("%s: asked the desk %d times, want %d", name, n, c.calls)
		}
	}
	for _, name := range []string{"escaped_test.go", "a/escaped_test.go", "c/d/stub.diff", "c/stub.diff"} {
		if _, err := os.Stat(filepath.Join(outside, name)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// write -wait stays while no task needs tests, and asks again as soon as the live
// feed says that one waits for somebody to write them. It ends at once if the
// desk refuses for good.
func TestDeskWriteWaits(t *testing.T) {
	none := fmt.Errorf("%w on problem followed: 1 has its tests", desk.ErrNoItem)
	w := newDeskWorld(t)
	w.login()
	feed := w.liveFeed()
	w.write = func(n int) error { return []error{none, errFullHands, nil}[n-1] }
	s := w.seat("write", "-problem", "followed", "-wait", "1h")
	feed.connection()
	if got := s.rest(); got != 5*time.Minute {
		t.Errorf("rests %s when the feed says nothing", got)
	}
	// None of these is one to write tests for.
	is := map[string]desk.FeedTask{"f1": {State: desk.StateNoLock}, "f2": {State: desk.StateLeased},
		"f3": {State: desk.StateNoLock, Writing: &desk.Mover{Holder: "ann"}}}
	feed.says("snapshot", is)
	is["f2"] = desk.FeedTask{State: desk.StateOpen}
	feed.says("change", is)
	time.Sleep(50 * time.Millisecond)
	if n := w.count(desk.ToolWriteNext); n != 1 {
		t.Fatalf("asked %d times when none needed tests", n)
	}
	is["f1"] = desk.FeedTask{State: desk.StateNoLock, Turn: desk.TurnWriter}
	feed.says("change", is)
	s.rest()
	if n := w.count(desk.ToolWriteNext); n != 2 {
		t.Fatalf("asked %d times when one needed tests", n)
	}
	is["f2"] = desk.FeedTask{State: desk.StateOpen, Turn: desk.TurnWriter}
	feed.says("change", is)
	if err := s.ends(); err != nil || !strings.HasPrefix(s.out.String(), "You hold task t2 of problem followed, to write its tests.") {
		t.Fatalf("ended with %v, and printed %q", err, s.out.String())
	}
	if want := "Waiting for a task that needs tests until " + localTime(w.clock().Add(time.Hour)) + ": " + none.Error() + ".\n"; s.log.String() != want {
		t.Errorf("said %q, want %q", s.log.String(), want)
	}
	if n := w.asked(desk.ToolWriteNext, desk.WriteIn{Problem: "followed", Until: w.clock().Add(time.Hour)}); n != 3 {
		t.Errorf("said until when %d times: %+v", n, w.calls)
	}

	w.write = func(int) error { return fmt.Errorf("%w: agent planner may only read", desk.ErrNotAllowed) }
	s = w.seat("write", "-problem", "followed", "-wait", "1h")
	if err := s.ends(); !errors.Is(err, errDeskRefused) || s.log.Len() > 0 {
		t.Errorf("for good: ended with %v, and said %q", err, s.log.String())
	}
}

// Told which task to do, write waits for that one, however many others need
// tests meanwhile.
func TestDeskWriteWaitsForATask(t *testing.T) {
	none := fmt.Errorf("%w on problem followed: f2, the one you asked for, has somebody on its tests", desk.ErrNoItem)
	w := newDeskWorld(t)
	w.login()
	feed := w.liveFeed()
	w.write = func(n int) error { return []error{none, nil}[n-1] }
	s := w.seat("write", "-problem", "followed", "-task", "f2", "-wait", "1h")
	feed.connection()
	s.rest()
	is := map[string]desk.FeedTask{"f1": {State: desk.StateNoLock, Turn: desk.TurnWriter}, "f2": {State: desk.StateNoLock, Writing: &desk.Mover{Holder: "ann"}}}
	feed.says("snapshot", is)
	is["f3"] = desk.FeedTask{State: desk.StateNoLock, Turn: desk.TurnWriter}
	feed.says("change", is)
	time.Sleep(50 * time.Millisecond)
	if n := w.count(desk.ToolWriteNext); n != 1 {
		t.Fatalf("asked %d times when others needed tests", n)
	}
	is["f2"] = desk.FeedTask{State: desk.StateNoLock, Turn: desk.TurnWriter}
	feed.says("change", is)
	if err := s.ends(); err != nil || !strings.HasPrefix(s.out.String(), "You hold task t2 of problem followed, to write its tests.") {
		t.Fatalf("ended with %v, and printed %q", err, s.out.String())
	}
	if want := "Waiting for task f2 to need tests until " + localTime(w.clock().Add(time.Hour)) + ": " + none.Error() + ".\n"; s.log.String() != want {
		t.Errorf("said %q, want %q", s.log.String(), want)
	}
	if n := w.asked(desk.ToolWriteNext, desk.WriteIn{Problem: "followed", Task: "f2", Until: w.clock().Add(time.Hour)}); n != 2 {
		t.Errorf("asked for that one %d times: %+v", n, w.calls)
	}
}
