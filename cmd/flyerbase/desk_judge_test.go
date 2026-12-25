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

// judgeTools gives a stand-in desk server the tools for judging objections. Problem
// drained has none to judge, and problem escape sends a test file whose path leaves
// the spec's directory. An agent that agrees with the tests t1-7-late is too late
// for the change to go back.
func (w *deskWorld) judgeTools(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{Name: desk.ToolJudgeNext}, func(_ context.Context, req *mcp.CallToolRequest, in desk.JudgeNextIn) (*mcp.CallToolResult, desk.JudgeOut, error) {
		w.record(req, desk.ToolJudgeNext, in)
		if in.Problem == "drained" {
			return nil, desk.JudgeOut{}, fmt.Errorf("%w on problem drained: no change fails tests that an agent brought", desk.ErrNoObjection)
		}
		return nil, judgeOut(in.Problem, in.Files), nil
	})
	mcp.AddTool(srv, &mcp.Tool{Name: desk.ToolJudge}, func(_ context.Context, req *mcp.CallToolRequest, in desk.JudgeIn) (*mcp.CallToolResult, desk.Judgment, error) {
		who := w.record(req, desk.ToolJudge, in)
		return nil, desk.Judgment{Opinion: desk.Opinion{Holder: person(who), Agent: who, Model: "claude-opus-5", Seat: desk.SeatOwn, Agrees: in.Agrees, Says: strings.TrimSpace(in.Says),
			Tokens: in.Tokens, At: noonAnd(3)}, Spec: in.Spec, Task: "t1", Handin: "t1-7", SentBack: in.Agrees && in.Spec != "t1-7-late"}, nil
	})
}

// judgeOut is the objection that the stand-in desk gives to judge.
func judgeOut(problem string, files bool) desk.JudgeOut {
	out := desk.JudgeOut{Objection: desk.ToJudge{Problem: problem, Task: "t1", Title: "Double", Spec: "t1-7-0123456789abcdef", Card: "c7", Handin: "t1-7",
		Pull: "https://github.com/acme/app/pull/7", Head: strings.Repeat("a", 40), Base: strings.Repeat("b", 40), Waiting: 1},
		Brief: "<objection-brief>\nthe tests\x1b[2J\n</objection-brief>", Then: desk.JudgeThen}
	if problem == "again" {
		out.Objection.Waiting = 2
	}
	if files {
		out.Files = briefFiles(problem)
	}
	return out
}

// judge takes an objection and says how to get the change, how to run the tests on
// it and how to say whether they are right. With -dir, the spec that has them is
// there, with all its tests.
func TestDeskJudge(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	says := func(problem, waits, dir string) string {
		a, b := strings.Repeat("a", 40), strings.Repeat("b", 40)
		run := "To run the tests on it yourself, ask again with -dir NEW_DIR, for the task's spec with them in it.\n"
		if dir != "" {
			run = "\nWrote the spec file with the tests that came with the objection, and all its tests, to " + dir + ".\n" +
				"Once you have read them, this runs them on the change, in that clone:\n" +
				"  flyerbase problems spec-check -spec " + filepath.Join(dir, "task.yaml") + " -base " + b + " -against " + a + "\n"
		}
		return "Judge the objection to the change for task t1 of problem " + problem + "; " + waits + " for you.\n\n<objection-brief>\nthe tests\uFFFD[2J\n</objection-brief>\n\n" + desk.JudgeThen + "\n" +
			"\nThis gets the change, in a clone of the repository, and shows it:\n  git fetch origin " + b + " " + a + "\n  git diff " + b + "..." + a + "\n" + run +
			"\nThen say whether the tests are right that the change fails:\n  flyerbase desk judge -problem " + problem + " -spec t1-7-0123456789abcdef -agrees -text 'WHY' -tokens TOKENS -config '" + w.config + "'\n" +
			"Say -disagrees in place of -agrees if they ask for more than the task does, or you can't tell. The change stays then.\n"
	}
	if got, want := w.must("judge", "-problem", "pilot"), says("pilot", "1 objection waits", ""); got != want {
		t.Errorf("judge says\n%s\nwant\n%s", got, want)
	}
	if c := w.lastCall(); c.tool != desk.ToolJudgeNext || c.who == "" || !reflect.DeepEqual(c.in, desk.JudgeNextIn{Problem: "pilot"}) {
		t.Errorf("without -dir, it calls %+v", c)
	}
	dir := filepath.Join(t.TempDir(), "t1")
	if got, want := w.must("judge", "-problem", "again", "-dir", dir), says("again", "2 objections wait", dir); got != want {
		t.Errorf("with -dir, judge says\n%s\nwant\n%s", got, want)
	}
	if got := tree(t, dir); !reflect.DeepEqual(got, briefFiles("again")) {
		t.Errorf("it wrote %q", got)
	}

	var o desk.JudgeOut
	last := filepath.Join(t.TempDir(), "json")
	if err := json.Unmarshal([]byte(w.must("judge", "-problem", "again", "-json", "-skip", "t2-1-a", "-skip", "t3-1-b", "-dir", last)), &o); err != nil || !reflect.DeepEqual(o, judgeOut("again", true)) {
		t.Errorf("as JSON: %+v, %v", o, err)
	}
	if c := w.lastCall(); !reflect.DeepEqual(c.in, desk.JudgeNextIn{Problem: "again", Files: true, Skip: []string{"t2-1-a", "t3-1-b"}}) || len(tree(t, last)) == 0 {
		t.Errorf("as JSON, it calls %+v, and writes %q", c, tree(t, last))
	}
}

// With -spec, judge says whether tests are right, once, and what comes of that.
func TestDeskJudgeSays(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	const (
		back  = "goes back. The tests are the task's own now, so the next change has to pass them."
		stays = "stays, and what you said stands beside the objection, for the person who decides about it."
		late  = "hasn't gone back yet, though you agree with the tests: the desk does that when it next looks, unless the change doesn't count any more, or a person has to decide by now."
	)
	for _, c := range []struct {
		args []string
		in   string
		want desk.JudgeIn
		says string
	}{
		{args: []string{"-spec", "t1-7-a", "-agrees", "-text", "It says so."}, want: desk.JudgeIn{Problem: "pilot", Spec: "t1-7-a", Agrees: true, Says: "It says so."}, says: back},
		{args: []string{"-spec", "t1-7-late", "-agrees", "-text", "It says so."}, want: desk.JudgeIn{Problem: "pilot", Spec: "t1-7-late", Agrees: true, Says: "It says so."}, says: late},
		{args: []string{"-spec", "t1-7-a", "-disagrees", "-tokens", "1200", "-file", w.file("why.txt", "It's \"more\"\nthan asked.")},
			want: desk.JudgeIn{Problem: "pilot", Spec: "t1-7-a", Says: "It's \"more\"\nthan asked.\n", Tokens: 1200}, says: stays},
		{args: []string{"-spec", "t1-7-a", "-disagrees", "-file", "-"}, in: "I can't tell.", want: desk.JudgeIn{Problem: "pilot", Spec: "t1-7-a", Says: "I can't tell."}, says: stays},
	} {
		out, _, err := w.runIn(c.in, append([]string{"judge", "-problem", "pilot"}, c.args...)...)
		if want := "The change for task t1 of problem pilot " + c.says + "\n"; err != nil || out != want {
			t.Errorf("%q: %q, %v; want %q", c.args, out, err, want)
		}
		if got := w.lastCall(); got.tool != desk.ToolJudge || got.who == "" || !reflect.DeepEqual(got.in, c.want) {
			t.Errorf("%q calls %+v, want %+v", c.args, got, c.want)
		}
	}
	var j desk.Judgment
	if err := json.Unmarshal([]byte(w.must("judge", "-problem", "pilot", "-spec", "t1-7-a", "-agrees", "-text", "Right.", "-json")), &j); err != nil ||
		j.Spec != "t1-7-a" || !j.Agrees || !j.SentBack || j.Says != "Right." || !j.At.Equal(noonAnd(3)) {
		t.Errorf("as JSON: %+v, %v", j, err)
	}
}

// What can't work says so before the desk is asked, where it can.
func TestDeskJudgeMistakes(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	used, outside := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(used, "mine"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	const (
		about  = "name the tests that you have judged with -spec"
		which  = "say -agrees or -disagrees, one of them"
		why    = "say why with -text or -file, one of them"
		taking = "-spec says whether tests are right that you have judged: -dir and -skip are for taking some"
	)
	says := func(args ...string) []string {
		return append([]string{"-problem", "pilot", "-spec", "t1-7-a"}, args...)
	}
	for name, c := range map[string]struct {
		args    []string
		want    string
		refused bool
		calls   int
	}{
		"no problem":                 {want: "-problem is required"},
		"an argument":                {args: []string{"-problem", "pilot", "t1-7-a"}, want: `unexpected argument "t1-7-a"`},
		"a text about nothing":       {args: []string{"-problem", "pilot", "-text", "Right."}, want: about},
		"a file about nothing":       {args: []string{"-problem", "pilot", "-file", "-"}, want: about},
		"a yes to nothing":           {args: []string{"-problem", "pilot", "-agrees"}, want: about},
		"a no to nothing":            {args: []string{"-problem", "pilot", "-disagrees"}, want: about},
		"tokens for nothing":         {args: []string{"-problem", "pilot", "-tokens", "7"}, want: about},
		"neither yes nor no":         {args: says("-text", "Right."), want: which},
		"yes and no":                 {args: says("-agrees", "-disagrees", "-text", "Right."), want: which},
		"no text":                    {args: says("-agrees"), want: why},
		"two texts":                  {args: says("-disagrees", "-text", "No.", "-file", "-"), want: why},
		"a word to take one":         {args: says("-agrees", "-text", "Right.", "-dir", outside), want: taking},
		"a word to pass one over":    {args: says("-agrees", "-text", "Right.", "-skip", "t2-1-a"), want: taking},
		"a file that there isn't":    {args: says("-agrees", "-file", filepath.Join(outside, "none")), want: "no such file"},
		"a text with a key":          {args: says("-agrees", "-text", "AKIA"+strings.Repeat("A", 16)), want: "the note looks as if it had an API key in it"},
		"a directory that is in use": {args: []string{"-problem", "pilot", "-dir", used}, want: "isn't empty"},
		"none":                       {args: []string{"-problem", "drained"}, want: "no objection waits for you to judge it on problem drained: no change fails tests that an agent brought", refused: true, calls: 1},
		"a test file elsewhere":      {args: []string{"-problem", "escape", "-dir", filepath.Join(outside, "a", "b")}, want: "the desk sent a test file at", calls: 1},
		"no spec file":               {args: []string{"-problem", "nospec", "-dir", filepath.Join(outside, "c")}, want: "the desk sent no spec file to write", calls: 1},
	} {
		before := w.count(desk.ToolJudgeNext) + w.count(desk.ToolJudge)
		out, _, err := w.run(append([]string{"judge"}, c.args...)...)
		if err == nil || !strings.Contains(err.Error(), c.want) || errors.Is(err, errDeskRefused) != c.refused || out != "" {
			t.Errorf("%s: %v, and printed %q; want %q", name, err, out, c.want)
		}
		if n := w.count(desk.ToolJudgeNext) + w.count(desk.ToolJudge) - before; n != c.calls {
			t.Errorf("%s: asked the desk %d times, want %d", name, n, c.calls)
		}
	}
	for path := range tree(t, outside) {
		if strings.Contains(path, "escaped") {
			t.Errorf("it wrote %s", path)
		}
	}
}
