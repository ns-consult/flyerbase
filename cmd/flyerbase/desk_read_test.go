package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ns-consult/flyerbase/internal/desk"
)

// readTools gives a stand-in desk server the tools for reading changes. Problem
// drained has none to read, problem escape sends a test file whose path leaves the
// spec's directory, problem again gives a change whose tests stubFakes pass, and
// problem badname one with a wrong fix whose name leaves the directory.
func (w *deskWorld) readTools(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{Name: desk.ToolReadNext}, func(_ context.Context, req *mcp.CallToolRequest, in desk.ReadNextIn) (*mcp.CallToolResult, desk.ReadOut, error) {
		w.record(req, desk.ToolReadNext, in)
		if in.Problem == "drained" {
			return nil, desk.ReadOut{}, fmt.Errorf("%w on problem drained: no change that passed waits for a release", desk.ErrNoChange)
		}
		return nil, readOut(in.Problem, in.Files), nil
	})
	mcp.AddTool(srv, &mcp.Tool{Name: desk.ToolRead}, func(_ context.Context, req *mcp.CallToolRequest, in desk.ReadIn) (*mcp.CallToolResult, desk.Reading, error) {
		who := w.record(req, desk.ToolRead, in)
		return nil, desk.Reading{Handin: in.Handin, Task: "t1", Holder: person(who), Agent: who, Model: "claude-opus-5", Seat: desk.SeatOwn,
			Objects: in.Objects, Says: strings.TrimSpace(in.Says), Tokens: in.Tokens, At: noonAnd(3)}, nil
	})
}

// readOut is the change that the stand-in desk gives to read.
func readOut(problem string, files bool) desk.ReadOut {
	out := desk.ReadOut{Change: desk.ToRead{Problem: problem, Task: "t1", Title: "Double", Handin: "t1-7", Pull: "https://github.com/acme/app/pull/7",
		Head: strings.Repeat("a", 40), Base: strings.Repeat("b", 40), Waiting: 1}, Brief: "<change-brief>\nthe change\x1b[2J\n</change-brief>", Then: desk.ReadThen}
	switch problem {
	case "again":
		out.Change.Waiting, out.Fakes = 2, stubFakes
	case "badname":
		out.Fakes = []desk.FakePatch{{Name: "../stub", Patch: "x"}}
	}
	if !files {
		out.Fakes = nil
		return out
	}
	out.Files = briefFiles(problem)
	return out
}

// read takes a change and says how to get it and how to say what the agent found.
// With -dir, the task's spec and tests are there, and what is known to pass them.
func TestDeskRead(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	says := func(problem, waits, wrote string) string {
		a, b := strings.Repeat("a", 40), strings.Repeat("b", 40)
		return "Read the change for task t1 of problem " + problem + "; " + waits + " for you to read.\n\n<change-brief>\nthe change\uFFFD[2J\n</change-brief>\n\n" + desk.ReadThen + "\n" + wrote +
			"\nThis gets the change, in a clone of the repository, and shows it:\n  git fetch origin " + b + " " + a + "\n  git diff " + b + "..." + a + "\n" +
			"\nThen say what you found:\n  flyerbase desk read -problem " + problem + " -handin t1-7 -text 'WHAT YOU FOUND' -tokens TOKENS -config '" + w.config + "'\n" +
			"Add -objects if it doesn't do what the task asks for, or breaks something.\n"
	}
	if got, want := w.must("read", "-problem", "pilot"), says("pilot", "1 change waits", ""); got != want {
		t.Errorf("read says\n%s\nwant\n%s", got, want)
	}
	if c := w.lastCall(); c.tool != desk.ToolReadNext || c.who == "" || !reflect.DeepEqual(c.in, desk.ReadNextIn{Problem: "pilot"}) {
		t.Errorf("without -dir, it calls %+v", c)
	}

	dir := filepath.Join(t.TempDir(), "t1")
	if got, want := w.must("read", "-problem", "pilot", "-dir", dir), says("pilot", "1 change waits", "\nWrote the spec file and its locked tests to "+dir+".\n"); got != want {
		t.Errorf("with -dir, read says\n%s\nwant\n%s", got, want)
	}
	if got := tree(t, dir); !reflect.DeepEqual(got, briefFiles("pilot")) {
		t.Errorf("it wrote %q", got)
	}
	again := filepath.Join(t.TempDir(), "again")
	if got, want := w.must("read", "-problem", "again", "-dir", again), says("again", "2 changes wait",
		"\nWrote the spec file and its locked tests to "+again+", and the wrong fixes that pass them to "+filepath.Join(again, "fakes")+".\n"); got != want {
		t.Errorf("with wrong fixes, read says\n%s\nwant\n%s", got, want)
	}
	if got := tree(t, again); len(got) != 4 || got["fakes/stub.diff"] != stubFakes[0].Patch || got["fakes/stub-2.diff"] != stubFakes[1].Patch {
		t.Errorf("it wrote %q", got)
	}

	var o desk.ReadOut
	last := filepath.Join(t.TempDir(), "json")
	if err := json.Unmarshal([]byte(w.must("read", "-problem", "again", "-json", "-skip", "t2-1", "-skip", "t3-1", "-dir", last)), &o); err != nil || !reflect.DeepEqual(o, readOut("again", true)) {
		t.Errorf("as JSON: %+v, %v", o, err)
	}
	if c := w.lastCall(); !reflect.DeepEqual(c.in, desk.ReadNextIn{Problem: "again", Files: true, Skip: []string{"t2-1", "t3-1"}}) || len(tree(t, last)) != 4 {
		t.Errorf("as JSON, it calls %+v, and writes %q", c, tree(t, last))
	}
}

// With -handin, read says what the agent found, once and for the person who
// decides.
func TestDeskReadFound(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	for _, c := range []struct {
		args []string
		in   string
		want desk.ReadIn
		says string
	}{
		{args: []string{"-text", "I tried 0 and -3."}, want: desk.ReadIn{Problem: "pilot", Handin: "t1-7", Says: "I tried 0 and -3."}, says: "that you have no objection"},
		{args: []string{"-text", "Wrong for -3.", "-objects", "-tokens", "1200"}, want: desk.ReadIn{Problem: "pilot", Handin: "t1-7", Says: "Wrong for -3.", Objects: true, Tokens: 1200}, says: "your objection"},
		{args: []string{"-file", w.file("found.txt", "It's \"fine\",\nfor all that I tried.")}, want: desk.ReadIn{Problem: "pilot", Handin: "t1-7", Says: "It's \"fine\",\nfor all that I tried.\n"}, says: "that you have no objection"},
		{args: []string{"-file", "-"}, in: "From standard input.", want: desk.ReadIn{Problem: "pilot", Handin: "t1-7", Says: "From standard input."}, says: "that you have no objection"},
	} {
		out, _, err := w.runIn(c.in, append([]string{"read", "-problem", "pilot", "-handin", "t1-7"}, c.args...)...)
		if want := "Beside the change for task t1 of problem pilot stands " + c.says + " now, for the person who decides about it.\n"; err != nil || out != want {
			t.Errorf("%q: %q, %v; want %q", c.args, out, err, want)
		}
		if got := w.lastCall(); got.tool != desk.ToolRead || got.who == "" || got.in != any(c.want) {
			t.Errorf("%q calls %+v, want %+v", c.args, got, c.want)
		}
	}
	var r desk.Reading
	if err := json.Unmarshal([]byte(w.must("read", "-problem", "pilot", "-handin", "t1-7", "-text", "Fine.", "-json")), &r); err != nil || r.Handin != "t1-7" || r.Says != "Fine." || !r.At.Equal(noonAnd(3)) {
		t.Errorf("as JSON: %+v, %v", r, err)
	}
}

// What can't work says so before the desk is asked, where it can.
func TestDeskReadMistakes(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	used, outside := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(used, "mine"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	const once, taking = "say what you found with -text or -file, one of them", "-handin says what you found in a change that you have read: -dir and -skip are for taking one"
	for name, c := range map[string]struct {
		args    []string
		want    string
		refused bool
		calls   int
	}{
		"no problem":                 {want: "-problem is required"},
		"an argument":                {args: []string{"-problem", "pilot", "t2"}, want: `unexpected argument "t2"`},
		"a text about nothing":       {args: []string{"-problem", "pilot", "-text", "Fine."}, want: "name the hand-in that you have read with -handin"},
		"a file about nothing":       {args: []string{"-problem", "pilot", "-file", "-"}, want: "name the hand-in that you have read with -handin"},
		"an objection to nothing":    {args: []string{"-problem", "pilot", "-objects"}, want: "name the hand-in that you have read with -handin"},
		"tokens for nothing":         {args: []string{"-problem", "pilot", "-tokens", "7"}, want: "name the hand-in that you have read with -handin"},
		"no text":                    {args: []string{"-problem", "pilot", "-handin", "t1-7"}, want: once},
		"two texts":                  {args: []string{"-problem", "pilot", "-handin", "t1-7", "-text", "Fine.", "-file", "-"}, want: once},
		"a text to take one":         {args: []string{"-problem", "pilot", "-handin", "t1-7", "-text", "Fine.", "-dir", outside}, want: taking},
		"a text to pass one over":    {args: []string{"-problem", "pilot", "-handin", "t1-7", "-text", "Fine.", "-skip", "t2-1"}, want: taking},
		"a file that there isn't":    {args: []string{"-problem", "pilot", "-handin", "t1-7", "-file", filepath.Join(outside, "none")}, want: "no such file"},
		"a text with a key":          {args: []string{"-problem", "pilot", "-handin", "t1-7", "-text", "AKIA" + strings.Repeat("A", 16)}, want: "the note looks as if it had an API key in it"},
		"a directory that is in use": {args: []string{"-problem", "pilot", "-dir", used}, want: "isn't empty"},
		"none":                       {args: []string{"-problem", "drained"}, want: "no change waits for you to read it on problem drained: no change that passed waits for a release", refused: true, calls: 1},
		"a test file elsewhere":      {args: []string{"-problem", "escape", "-dir", filepath.Join(outside, "a", "b")}, want: "the desk sent a test file at", calls: 1},
		"a wrong fix elsewhere":      {args: []string{"-problem", "badname", "-dir", filepath.Join(outside, "c", "d")}, want: "the desk sent a fake named", calls: 1},
		"no spec file":               {args: []string{"-problem", "nospec", "-dir", filepath.Join(outside, "e")}, want: "the desk sent no spec file to write", calls: 1},
	} {
		before := w.count(desk.ToolReadNext) + w.count(desk.ToolRead)
		out, _, err := w.run(append([]string{"read"}, c.args...)...)
		if err == nil || !strings.Contains(err.Error(), c.want) || errors.Is(err, errDeskRefused) != c.refused || out != "" {
			t.Errorf("%s: %v, and printed %q; want %q", name, err, out, c.want)
		}
		if n := w.count(desk.ToolReadNext) + w.count(desk.ToolRead) - before; n != c.calls {
			t.Errorf("%s: asked the desk %d times, want %d", name, n, c.calls)
		}
	}
	for path := range tree(t, outside) {
		if strings.Contains(path, "escaped") || strings.HasPrefix(path, "c/") && strings.HasSuffix(path, "stub.diff") {
			t.Errorf("it wrote %s", path)
		}
	}
}
