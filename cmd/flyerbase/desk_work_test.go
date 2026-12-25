package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ns-consult/flyerbase/internal/desk"
)

// workTool gives a stand-in desk server desk_work_next. It gives what the tool
// for the kind that w.work names would, or a task to make its change.
func (w *deskWorld) workTool(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{Name: desk.ToolWorkNext}, func(_ context.Context, req *mcp.CallToolRequest, in desk.WorkIn) (*mcp.CallToolResult, desk.WorkOut, error) {
		w.record(req, desk.ToolWorkNext, in)
		out := desk.WorkOut{Kind: desk.WorkChange}
		if w.work != nil {
			var err error
			if out.Kind, err = w.work(w.count(desk.ToolWorkNext)); err != nil {
				return nil, desk.WorkOut{}, err
			}
		}
		switch out.Kind {
		case desk.WorkAttack:
			a := reviewOut(in.Problem)
			out.Attack = &a
		case desk.WorkChange:
			c := nextOut(in.Problem, in.Files)
			out.Change = &c
		case desk.WorkTests:
			t := w.writeOut(in.Problem, in.Files)
			out.Tests = &t
		}
		return nil, out, nil
	})
}

// gives has desk_work_next give work of one kind.
func (w *deskWorld) gives(kind string) {
	w.work = func(int) (string, error) { return kind, nil }
}

// tree is what a directory holds, by path.
func tree(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		out[filepath.ToSlash(rel)] = string(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// work says and writes what the command for only that kind of work does, and
// how to ask for more.
func TestDeskWork(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	more := func(problem string) string {
		return "\nWhen you are through with it, ask for more:\n  flyerbase desk work -problem " + problem + " -dir NEW_DIR -config '" + w.config + "'\n"
	}
	for kind, command := range map[string]string{desk.WorkAttack: "review", desk.WorkChange: "next", desk.WorkTests: "write"} {
		w.gives(kind)
		for _, problem := range []string{"pilot", "again", "collected"} {
			dir := filepath.Join(t.TempDir(), "new")
			said := w.must(command, "-problem", problem, "-dir", dir)
			wrote := tree(t, dir)
			if err := os.RemoveAll(dir); err != nil {
				t.Fatal(err)
			}
			if got := w.must("work", "-problem", problem, "-dir", dir); got != said+more(problem) {
				t.Errorf("%s of problem %s: work says\n%s\nand %s\n%s", kind, problem, got, command, said)
			}
			if got := tree(t, dir); len(got) == 0 || !reflect.DeepEqual(got, wrote) {
				t.Errorf("%s of problem %s: work writes %q, and %s %q", kind, problem, got, command, wrote)
			}
		}
		if got, want := w.must("work", "-problem", "pilot"), w.must(command, "-problem", "pilot")+more("pilot"); got != want {
			t.Errorf("%s without a directory: work says\n%s\nwant\n%s", kind, got, want)
		}

		// As JSON it is the desk's answer and nothing else. The files are there too.
		dir := filepath.Join(t.TempDir(), "json")
		var o desk.WorkOut
		if err := json.Unmarshal([]byte(w.must("work", "-problem", "pilot", "-json", "-dir", dir, "-skip", "s-t7", "-skip", "s-t8")), &o); err != nil || o.Kind != kind || o.Attack == nil && o.Change == nil && o.Tests == nil {
			t.Errorf("%s as JSON: %+v, %v", kind, o, err)
		}
		if c := w.lastCall(); c.who == "" || !reflect.DeepEqual(c.in, desk.WorkIn{Problem: "pilot", Files: true, Skip: []string{"s-t7", "s-t8"}}) || len(tree(t, dir)) == 0 {
			t.Errorf("%s as JSON asked for %+v, and wrote %q", kind, c, tree(t, dir))
		}
	}
	if w.count(desk.ToolWorkNext) != 15 || w.asked(desk.ToolWorkNext, desk.WorkIn{Problem: "again", Files: true}) != 3 || w.asked(desk.ToolWorkNext, desk.WorkIn{Problem: "pilot"}) != 3 {
		t.Errorf("the desk got %+v", w.calls)
	}
}

// What can't work says so, before the desk is asked where it can. An agent that
// holds a task by then hears that it does.
func TestDeskWorkMistakes(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	used, outside := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(used, "mine"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	n := 0
	elsewhere := func() string { n++; return filepath.Join(outside, fmt.Sprint(n), "a", "b") }
	none := fmt.Errorf("%w on problem pilot now: no task is ready", desk.ErrNoWork)
	for name, c := range map[string]struct {
		kind    string
		says    error
		args    []string
		want    string
		refused bool
		calls   int
	}{
		"no problem":                   {want: "-problem is required"},
		"an argument":                  {args: []string{"-problem", "pilot", "t2"}, want: `unexpected argument "t2"`},
		"a directory that is in use":   {args: []string{"-problem", "pilot", "-dir", used}, want: "isn't empty"},
		"none":                         {says: none, args: []string{"-problem", "pilot"}, want: none.Error(), refused: true, calls: 1},
		"another kind":                 {kind: "dance", args: []string{"-problem", "pilot"}, want: "the desk gave you work of a kind that this flyerbase doesn't know (dance): install the newest one", calls: 1},
		"a file to attack elsewhere":   {kind: desk.WorkAttack, args: []string{"-problem", "escape", "-dir", elsewhere()}, want: "the desk sent a test file at", calls: 1},
		"a task's test file elsewhere": {kind: desk.WorkChange, args: []string{"-problem", "escape", "-dir", elsewhere()}, want: "you hold task t1, but the desk sent a test file at", calls: 1},
		"an item's file elsewhere":     {kind: desk.WorkTests, args: []string{"-problem", "escape", "-dir", elsewhere()}, want: "you hold task t2, but the desk sent a test file at", calls: 1},
	} {
		w.work = func(int) (string, error) { return c.kind, c.says }
		before := w.count(desk.ToolWorkNext)
		out, _, err := w.run(append([]string{"work"}, c.args...)...)
		if err == nil || !strings.Contains(err.Error(), c.want) || errors.Is(err, errDeskRefused) != c.refused || out != "" {
			t.Errorf("%s: %v, and printed %q; want %q", name, err, out, c.want)
		}
		if n := w.count(desk.ToolWorkNext) - before; n != c.calls {
			t.Errorf("%s: asked the desk %d times, want %d", name, n, c.calls)
		}
	}
	for path := range tree(t, outside) {
		if strings.Contains(path, "escaped") {
			t.Errorf("it wrote %s", path)
		}
	}
}

// work -wait stays while there is no work of any kind, and asks again as soon as
// any task moves, since one may get tests to attack wherever it stands. It ends
// at once if waiting doesn't help.
func TestDeskWorkWaits(t *testing.T) {
	none := fmt.Errorf("%w on problem followed now: no spec waits for a lock assistant; no task is ready", desk.ErrNoWork)
	w := newDeskWorld(t)
	w.login()
	feed := w.liveFeed()
	w.work = func(n int) (string, error) {
		if n < 3 {
			return "", none
		}
		return desk.WorkAttack, nil
	}
	dir := filepath.Join(t.TempDir(), "some")
	s := w.seat("work", "-problem", "followed", "-dir", dir, "-skip", "s-t7", "-wait", "1h")
	feed.connection()
	if got := s.rest(); got != 5*time.Minute {
		t.Errorf("rests %s when the feed says nothing", got)
	}
	is := map[string]desk.FeedTask{"f1": {State: desk.StateVerified}, "f2": {State: desk.StateNoLock, At: w.clock()}}
	feed.says("snapshot", is)
	s.rest()
	time.Sleep(50 * time.Millisecond)
	if n := w.count(desk.ToolWorkNext); n != 2 {
		t.Fatalf("asked %d times once it knew the board", n)
	}
	is["f2"] = desk.FeedTask{State: desk.StateNoLock, At: w.clock().Add(time.Second)}
	feed.says("change", is)
	if err := s.ends(); err != nil || !strings.HasPrefix(s.out.String(), "Attack spec s-t2 of task t2 (problem followed)") || tree(t, dir)["task.yaml"] != reviewSpec {
		t.Fatalf("ended with %v, printed %q, and wrote %q", err, s.out.String(), tree(t, dir))
	}
	if want := "Waiting for some work until " + localTime(w.clock().Add(time.Hour)) + ": " + none.Error() + ".\n"; s.log.String() != want {
		t.Errorf("said %q, want %q", s.log.String(), want)
	}
	if n := w.asked(desk.ToolWorkNext, desk.WorkIn{Problem: "followed", Files: true, Skip: []string{"s-t7"}, Until: w.clock().Add(time.Hour)}); n != 3 {
		t.Errorf("said until when %d times: %+v", n, w.calls)
	}

	for _, says := range []error{fmt.Errorf("%w: problem followed has spent 10 of its 10 tokens", desk.ErrOverBudget), fmt.Errorf("%w: agent planner may only read", desk.ErrNotAllowed)} {
		w.work = func(int) (string, error) { return "", says }
		s = w.seat("work", "-problem", "followed", "-wait", "1h")
		if err := s.ends(); !errors.Is(err, errDeskRefused) || !strings.Contains(err.Error(), says.Error()) || s.log.Len() > 0 {
			t.Errorf("ended with %v, and said %q", err, s.log.String())
		}
	}
}
