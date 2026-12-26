package deskcli

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ns-consult/flyerbase/internal/desk"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// splitTool gives a stand-in desk server the tool of an agent that judges the parts of an
// item. It makes three tasks of them with a yes.
func (w *deskWorld) splitTool(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{Name: desk.ToolSplit}, func(_ context.Context, req *mcp.CallToolRequest, in desk.SplitIn) (*mcp.CallToolResult, desk.Decided, error) {
		who := w.record(req, desk.ToolSplit, in)
		out := desk.Decided{Decision: desk.Decision{Holder: person(who), Agent: who, Model: "claude-opus-5", Seat: desk.SeatOwn, Says: strings.TrimSpace(in.Says), Tokens: in.Tokens, At: noonAnd(3)},
			Split: in.Split, Task: "s0\x1b", Agrees: in.Agrees}
		if in.Agrees {
			out.Parts = []string{"s1", "s2", "s3\x1b"}
		}
		return nil, out, nil
	})
}

// splitOut are the parts of an item that the stand-in desk gives to judge.
func splitOut(problem string) desk.SplitOut {
	out := desk.SplitOut{Item: desk.ToSplit{Problem: problem, Task: "s0", Title: "Read logs", Split: "s0-7", Waiting: 1},
		Brief: "<parts-brief>\nthe parts\x1b[2J\n</parts-brief>\n", Then: desk.SplitThen}
	if problem == "again" {
		out.Item.Waiting = 2
	}
	return out
}

// splitTasks are the tasks of the stand-in desk's problem split: s0 is made in four parts,
// of which s1 is done, alice works on s2, and s4 is made in parts itself. s6 was one. s8 is
// closed, and so is its only part. s7 waits for a yes to three, and an agent said no to
// two of t0.
func splitTasks() []desk.TaskStatus {
	return []desk.TaskStatus{
		{Task: "s0", Title: "Read \x1b[2Jlogs", Wants: "They are read.", State: desk.StateInParts, Parts: []string{"s1", "s2", "s3\x1b", "s4"},
			Split: &desk.Split{Parts: []problems.Part{{Title: "One", Wants: "It is one."}, {Title: "Two", Wants: "It is two."}}, Agreed: &desk.Decision{Holder: "olivia"}}},
		{Task: "s1", Title: "One", State: desk.StateMerged, PartOf: "s0"},
		{Task: "s2", Title: "Two \x1b", State: desk.StateLeased, PartOf: "s0", Holder: &desk.Holder{Holder: "alice", Model: "claude-opus-5", Seat: desk.SeatOwn}},
		{Task: "s3\x1b", Title: "Three", State: desk.StateNoLock, PartOf: "s0", After: []string{"s1", "s2"}, WaitsFor: []string{"s2"}},
		{Task: "s4", Title: "Four", State: desk.StateInParts, PartOf: "s0", After: []string{"s2", "s3\x1b"}, WaitsFor: []string{"s2", "s3\x1b"}, Parts: []string{"s5"}},
		{Task: "s5", Title: "Five", State: desk.StateNoLock, PartOf: "s4", WaitsFor: []string{"s2", "s3\x1b"}},
		{Task: "s6", Title: "Six", State: desk.StateClosed, PartOf: "s0"},
		{Task: "s7", Title: "Seven\x1b", State: desk.StateNoLock, Split: &desk.Split{Parts: []problems.Part{
			{Title: "Read\x1b it", Wants: "It is read.\nAll of it.\x1b\n"}, {Title: "Show it", Wants: "It is shown."}, {Title: "Print it", Wants: "It is printed.", After: []int{1, 2}},
		}}, Attention: []desk.Attention{{Reason: desk.NeedsSplit, Turn: desk.TurnJudge, Detail: "Whoever was to write its tests finds it too big for one change."}}},
		{Task: "s8", Title: "Eight", State: desk.StateClosed},
		{Task: "s9", Title: "Nine", State: desk.StateClosed, PartOf: "s8"},
		{Task: "t0", Title: "Ten\x1b", State: desk.StateNoLock, Split: &desk.Split{Parts: []problems.Part{{Title: "One\x1b", Wants: "It is one."}, {Title: "Two", Wants: "It is two.", After: []int{1}}},
			Refused: &desk.Decision{Holder: "bob\x1b", Agent: "client:codex:bob", Model: "gpt-5.1", Seat: desk.SeatOwn, Says: "It is one change.\nMake it at once.\x1b"}}},
	}
}

// An agent names the parts of an item in a file, as it gives that back.
func TestDeskReleaseInParts(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	const list = "- title: Read one\n  wants: It is read.\n- title: Show it\n  wants: It is shown.\n  after: [1]\n"
	parts := []problems.Part{{Title: "Read one", Wants: "It is read."}, {Title: "Show it", Wants: "It is shown.", After: []int{1}}}
	const says = "Gave task a0 back. Question pilot-1 on its problem's board asks whether to make it in these 2 parts. With a yes, each is a task of its own. " +
		"Any other answer comes to you with a later command, and to whoever writes its tests.\n"
	for _, args := range [][]string{{"-parts", w.file("parts.yaml", list)}, {"-parts", "-", "-why", "too_big"}} {
		out, _, err := w.runIn(list, append([]string{"release", "-task", "a0", "-note", "It is a lot.", "-tokens", "77"}, args...)...)
		if err != nil || out != says {
			t.Fatalf("%q: %v, printed %q, want %q", args, err, out, says)
		}
		if got := w.lastCall().in; !reflect.DeepEqual(got, desk.ReleaseIn{Task: "a0", Why: desk.WhyTooBig, Note: "It is a lot.", Parts: parts, Tokens: 77}) {
			t.Fatalf("%q: the desk got %+v", args, got)
		}
	}

	n := w.count(desk.ToolRelease)
	one := w.file("one.yaml", "- title: Read one\n  wants: It is read.\n")
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"-parts", one}, one + ": parts: an item is made in 2 parts at least"},
		{[]string{"-parts", one, "-why", "unclear"}, "-parts goes with -why too_big: leave one of them out"},
		{[]string{"-parts", one + ".not"}, "open " + one + ".not: no such file or directory"},
		{nil, "-why is required"},
	} {
		if out, _, err := w.run(append([]string{"release", "-task", "a0"}, c.args...)...); err == nil || err.Error() != c.want || out != "" {
			t.Errorf("%q: %v, printed %q; want %q", c.args, err, out, c.want)
		}
	}
	if w.count(desk.ToolRelease) != n {
		t.Error("the desk was asked all the same")
	}
}

// Whoever says yes to an item's parts reads which tasks those are now.
func TestDeskSaysYesToParts(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	olivia := w.userToken("olivia")
	const parts = " Task s0 is made in 3 parts now, and each is a task of its own: s1, s2 and s3\uFFFD.\n"
	for text, want := range map[string]string{
		"yes":   "Answered question too-big, as note n-7\uFFFD." + parts,
		"again": "It is on the board of problem split already, as note n-7\uFFFD." + parts,
	} {
		if out := w.must("say", "-problem", "split", "-answers", "too-big", "-text", text, "-token-file", olivia); out != want {
			t.Errorf("%q prints %q, want %q", text, out, want)
		}
	}
}

// The list of tasks says where the parts of an item stand, and which wait for others. The
// list of changes says what each is a part of.
func TestDeskShowsParts(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	out := w.must("tasks", "-problem", "split")
	if want := "\nToo big for one change, so made in parts:\n" +
		"  s0  Read \uFFFD[2Jlogs\n      s1: merged\n      s2: leased\n      s3\uFFFD: waits for s2\n      s4: waits for s2 and s3\uFFFD\n" +
		"  s4  Four\n      s5: waits for s2 and s3\uFFFD\n\nDoing now:\n"; !strings.Contains(out, want) {
		t.Errorf("the tasks\n%s\ndon't have\n%s", out, want)
	}
	if want := "\nWaits for an agent to judge its parts:\n  s7  too-big: Whoever was to write its tests finds it too big for one change.\n" +
		"\nTo be made in these parts, if somebody says yes:\n" +
		"  s7  Seven\uFFFD\n      1. Read\uFFFD it\n         It is read.\n         All of it.\uFFFD\n      2. Show it\n         It is shown.\n" +
		"      3. Print it (after 1 and 2)\n         It is printed.\n" +
		"\nNot to be made in these parts, by the agent that judged them:\n" +
		"  t0  Ten\uFFFD\n      1. One\uFFFD\n      2. Two (after 1)\n      No, says bob\uFFFD (own, gpt-5.1): It is one change.\n      Make it at once.\uFFFD\n"; !strings.HasSuffix(out, want) {
		t.Errorf("the tasks\n%s\ndon't end with\n%s", out, want)
	}
	if want := "4 waiting for a lock, 1 leased, 2 made in parts, 1 merged, 3 closed."; !strings.Contains(out, want) {
		t.Errorf("the tasks\n%s\ndon't have\n%s", out, want)
	}
	if out := w.must("tasks", "-problem", "pilot"); strings.Contains(out, "in parts") || strings.Contains(out, "in these parts") {
		t.Errorf("without any parts:\n%s", out)
	}
	out = w.must("changes", "-problem", "split")
	for _, want := range []string{
		"\n  A part of Read \uFFFD[2Jlogs (s0), beside: Read one, Show \uFFFDit.\n  A part of Four (s4), beside: Five.\n",
		"\n  A part of Eight (s8).\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the changes\n%s\ndon't have\n%s", out, want)
		}
	}
}

// Whoever closes an item reads which of its parts go with it, and who has to stop.
func TestDeskCloseParts(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	w.env["FLYERBASE_TOKEN"] = strings.TrimSpace(readFile(t, w.userToken("olivia")))
	for _, c := range []struct {
		args       []string
		shows, out string
	}{
		{[]string{"-task", "s0"}, "Close task s0 of problem split as olivia:\n  Read \uFFFD[2Jlogs\n\n  They are read.\n\n  It is made in parts, and these go with it:\n" +
			"    s2  Two \uFFFD: leased. alice (own, claude-opus-5) works on it, and has to stop\n    s3\uFFFD  Three: waiting for a lock\n    s4  Four: made in parts\n    s5  Five: waiting for a lock\nClose it? [y/N] ",
			"Closed task s0, and with it s2, s3\uFFFD, s4 and s5. Nobody gets them any more. To open them again, use -open.\n"},
		{[]string{"-task", "s8", "-open"}, "Open task s8 of problem split as olivia:\n  Eight\n\n  It is made in parts, and these go with it:\n    s9  Nine: closed\nOpen it? [y/N] ",
			"Opened task s8, and with it s9. They go on from where they stood.\n"},
		{[]string{"-task", "s7"}, "Close task s7 of problem split as olivia:\n  Seven\uFFFD\nClose it? [y/N] ", "Closed task s7. Nobody gets it any more. To open it again, use -open.\n"},
	} {
		out, shown, err := w.runIn("y\n", append([]string{"close", "-problem", "split"}, c.args...)...)
		if err != nil || out != c.out || shown != c.shows {
			t.Errorf("%q: %v, printed %q, and showed\n%s\nwant %q and\n%s", c.args, err, out, shown, c.out, c.shows)
		}
	}
	if _, _, err := w.run("close", "-problem", "split", "-task", "nope", "-yes"); err == nil || errors.Is(err, errDeskRefused) {
		t.Errorf("a task that isn't there: %v", err)
	}
}

// work gives an agent the parts that another one would make an item in, and says how to
// judge them and how to say what comes of it. They come without any files.
func TestDeskWorkGivesParts(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	w.gives(desk.WorkSplit)
	says := func(problem, waiting string) string {
		return "Judge the parts that an agent would make item s0 of problem " + problem + " in; " + waiting + " for you.\n" +
			"\n<parts-brief>\nthe parts\uFFFD[2J\n</parts-brief>\n\n" + desk.SplitThen + "\n" +
			"\nThen say whether to make it in these:\n  flyerbase desk split -problem " + problem + " -split s0-7 -agrees -text 'WHY' -config '" + w.config + "'\n" +
			"Say -disagrees in place of -agrees if any of that isn't so, or you can't tell, and what should be different. The item goes to whoever writes its tests next then.\n" +
			"\nWhen you are through with it, ask for more:\n  flyerbase desk work -problem " + problem + " -dir NEW_DIR -config '" + w.config + "'\n"
	}
	if got, want := w.must("work", "-problem", "pilot"), says("pilot", "1 item with parts waits"); got != want {
		t.Errorf("work says\n%s\nwant\n%s", got, want)
	}
	dir := filepath.Join(t.TempDir(), "new")
	if got, want := w.must("work", "-problem", "again", "-dir", dir, "-skip", "s0-6"), says("again", "2 items with parts wait"); got != want {
		t.Errorf("with -dir, work says\n%s\nwant\n%s", got, want)
	}
	if in := w.lastCall().in; !reflect.DeepEqual(in, desk.WorkIn{Problem: "again", Files: true, Skip: []string{"s0-6"}, Kinds: anyWork}) {
		t.Errorf("it asked for %+v", in)
	}
	var o desk.WorkOut
	if err := json.Unmarshal([]byte(w.must("work", "-problem", "pilot", "-json")), &o); err != nil || o.Kind != desk.WorkSplit || o.Split == nil || !reflect.DeepEqual(*o.Split, splitOut("pilot")) {
		t.Errorf("as JSON: %+v, %v", o, err)
	}
}

// split says whether to make an item in the parts that the agent got, once, and what comes
// of that.
func TestDeskSplit(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	const (
		made = "is made in parts now, and each is a task of its own: s1, s2 and s3\uFFFD."
		goes = "goes to whoever writes its tests next, who reads what you said."
	)
	for _, c := range []struct {
		args []string
		in   string
		want desk.SplitIn
		says string
	}{
		{args: []string{"-agrees", "-text", "It is all of it."}, want: desk.SplitIn{Agrees: true, Says: "It is all of it."}, says: made},
		{args: []string{"-disagrees", "-tokens", "1200", "-file", w.file("why.txt", "It's \"one\"\nchange.")}, want: desk.SplitIn{Says: "It's \"one\"\nchange.\n", Tokens: 1200}, says: goes},
		{args: []string{"-disagrees", "-file", "-"}, in: "I can't tell.", want: desk.SplitIn{Says: "I can't tell."}, says: goes},
	} {
		out, _, err := w.runIn(c.in, append([]string{"split", "-problem", "pilot", "-split", "s0-7"}, c.args...)...)
		if want := "Item s0\uFFFD of problem pilot " + c.says + "\n"; err != nil || out != want {
			t.Errorf("%q: %q, %v; want %q", c.args, out, err, want)
		}
		c.want.Problem, c.want.Split = "pilot", "s0-7"
		if got := w.lastCall(); got.tool != desk.ToolSplit || got.who == "" || !reflect.DeepEqual(got.in, c.want) {
			t.Errorf("%q calls %+v, want %+v", c.args, got, c.want)
		}
	}
	var is desk.Decided
	if err := json.Unmarshal([]byte(w.must("split", "-problem", "pilot", "-split", "s0-7", "-agrees", "-text", "Yes.", "-json")), &is); err != nil ||
		is.Split != "s0-7" || !is.Agrees || len(is.Parts) != 3 || is.Says != "Yes." || !is.At.Equal(noonAnd(3)) {
		t.Errorf("as JSON: %+v, %v", is, err)
	}
}

// What can't work says so before the desk is asked.
func TestDeskSplitMistakes(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	const (
		which = "-problem and -split are required: work gives you parts to judge, with their id"
		one   = "say -agrees or -disagrees, one of them"
		why   = "say why with -text or -file, one of them"
	)
	about := []string{"-problem", "pilot", "-split", "s0-7"}
	for name, c := range map[string]struct {
		args []string
		want string
	}{
		"no problem":              {[]string{"-split", "s0-7", "-agrees", "-text", "Yes."}, which},
		"no parts":                {[]string{"-problem", "pilot", "-agrees", "-text", "Yes."}, which},
		"an argument":             {append(about[:4:4], "-agrees", "s0-7"), `unexpected argument "s0-7"`},
		"neither yes nor no":      {append(about[:4:4], "-text", "Yes."), one},
		"yes and no":              {append(about[:4:4], "-agrees", "-disagrees", "-text", "Yes."), one},
		"no text":                 {append(about[:4:4], "-agrees"), why},
		"two texts":               {append(about[:4:4], "-agrees", "-text", "Yes.", "-file", "-"), why},
		"a file that there isn't": {append(about[:4:4], "-agrees", "-file", filepath.Join(t.TempDir(), "none")), "no such file"},
		"an empty text":           {append(about[:4:4], "-agrees", "-text", " "), "the note is empty"},
		"a text with a key":       {append(about[:4:4], "-agrees", "-text", "AKIA"+strings.Repeat("A", 16)), "the note looks as if it had an API key in it"},
	} {
		if out, _, err := w.run(append([]string{"split"}, c.args...)...); err == nil || !strings.Contains(err.Error(), c.want) || out != "" {
			t.Errorf("%s: %v, and printed %q; want %q", name, err, out, c.want)
		}
	}
	if n := w.count(desk.ToolSplit); n != 0 {
		t.Errorf("the desk was asked %d times", n)
	}
	w.isDown = true
	if out, _, err := w.run(append(append([]string{"split"}, about...), "-agrees", "-text", "Yes.")...); err == nil || out != "" {
		t.Errorf("from a desk that is down: %v, printed %q", err, out)
	}
	if !slices.Contains(anyWork, desk.WorkSplit) {
		t.Error("work doesn't ask for parts to judge")
	}
}
