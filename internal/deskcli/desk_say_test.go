package deskcli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ns-consult/flyerbase/internal/desk"
)

// sayTool gives a stand-in desk server desk_say. A question whose id is "mine"
// is the caller's own, one that is "done" was answered, "closed" was closed,
// what says "again" is on the board already, and an answer to "too-big" makes
// task s0 in parts.
func (w *deskWorld) sayTool(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{Name: desk.ToolSay}, func(_ context.Context, req *mcp.CallToolRequest, in desk.SayIn) (*mcp.CallToolResult, desk.Said, error) {
		who := w.record(req, desk.ToolSay, in)
		if w.said != nil {
			out, err := w.said(w.count(desk.ToolSay), in)
			return nil, out, err
		}
		n := desk.Note{ID: "n-7\x1b", Holder: who, Task: in.Task, Text: in.Text, Question: in.Question, Answers: in.Answers, To: in.To}
		switch {
		case in.Answers == "mine":
			return nil, desk.Said{}, fmt.Errorf("%w: you asked that yourself. If you know the answer by now, close the question", desk.ErrNotAllowed)
		case in.Closes == "done":
			return nil, desk.Said{Note: desk.Note{ID: in.Closes, Question: true, Answered: w.clock()}}, nil
		case in.Closes == "closed":
			return nil, desk.Said{Note: desk.Note{ID: in.Closes, Question: true, Answered: w.clock(), ClosedBy: "olivia"}}, nil
		case in.Closes != "":
			return nil, desk.Said{Note: desk.Note{ID: in.Closes, Question: true, Answered: w.clock(), ClosedBy: who}, New: true}, nil
		}
		out := desk.Said{Note: n, New: in.Text != "again"}
		if in.Answers == "too-big" {
			out.Task, out.Parts = "s0", []string{"s1", "s2", "s3\x1b"}
		}
		return nil, out, nil
	})
}

// An agent asks, answers and tells, and a person or a house agent does so with a
// token of their own.
func TestDeskSay(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	agent, olivia := w.saved().Agent, w.userToken("olivia")
	looks := desk.ProblemIn{Problem: "talked\x1b"}
	w.sent()
	for _, c := range []struct {
		name  string
		args  []string
		who   string
		looks bool // at the problem's agents first
		in    desk.SayIn
		out   string
	}{
		{"a question", []string{"-text", "Which error?", "-task", "t1", "-question"}, agent, false, desk.SayIn{Text: "Which error?", Task: "t1", Question: true},
			"Asked on the board of problem talked\uFFFD, as note n-7\uFFFD. The answer comes by itself with something that you ask the desk about this problem later on. Until then, go on with what doesn't depend on it.\n"},
		{"a note", []string{"-text", "I start with t1."}, agent, false, desk.SayIn{Text: "I start with t1."},
			"It is on the board of problem talked\uFFFD now, as note n-7\uFFFD.\n"},
		{"the same again", []string{"-text", "again", "-question"}, agent, false, desk.SayIn{Text: "again", Question: true},
			"It is on the board of problem talked\uFFFD already, as note n-7\uFFFD.\n"},
		{"an answer, as oneself", []string{"-text", "ErrNaN.", "-answers", "q1\x1b", "-token-file", olivia}, "olivia", false, desk.SayIn{Text: "ErrNaN.", Answers: "q1\x1b"},
			"Answered question q1\uFFFD, as note n-7\uFFFD.\n"},
		{"to an agent by its name", []string{"-text", "Do t3 next.", "-to", "antigravity", "-token-file", olivia, "-desk", w.desk.URL}, "olivia", true, desk.SayIn{Text: "Do t3 next.", To: "a1"},
			"It is on the board of problem talked\uFFFD now, as note n-7\uFFFD.\n"},
		{"to an agent by its id", []string{"-text", "Do t3 next.", "-to", "a2"}, agent, true, desk.SayIn{Text: "Do t3 next.", To: "a2"},
			"It is on the board of problem talked\uFFFD now, as note n-7\uFFFD.\n"},
		{"as a house agent", []string{"-text", "ErrNaN.", "-answers", "q1", "-workload-token-file", w.ciToken(ciMain), "-auth", w.auth.URL, "-desk", w.desk.URL}, "planner", false,
			desk.SayIn{Text: "ErrNaN.", Answers: "q1"}, "Answered question q1, as note n-7\uFFFD.\n"},
		{"closing one", []string{"-closes", "q1\x1b"}, agent, false, desk.SayIn{Closes: "q1\x1b"}, "Closed question q1\uFFFD.\n"},
		{"closing one that is closed", []string{"-closes", "closed"}, agent, false, desk.SayIn{Closes: "closed"}, "Question closed is closed already.\n"},
		{"closing one that was answered", []string{"-closes", "done"}, agent, false, desk.SayIn{Closes: "done"}, "Question done has an answer already.\n"},
	} {
		out, _, err := w.run(append([]string{"say", "-problem", "talked\x1b"}, c.args...)...)
		if err != nil || out != c.out {
			t.Errorf("%s: %v, printed %q, want %q", c.name, err, out, c.out)
		}
		c.in.Problem = "talked\x1b"
		want := []deskCall{{desk.ToolSay, c.who, c.in}}
		if c.looks {
			want = append([]deskCall{{desk.ToolStatus, c.who, looks}}, want...)
		}
		if got := w.sent(); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: the desk got %+v, want %+v", c.name, got, want)
		}
	}

	// The text comes from a file or standard input too, and the answer as JSON.
	for _, from := range []string{w.file("note.txt", "Two\nlines."), "-"} {
		out, _, err := w.runIn("Two\nlines.\n", "say", "-problem", "pilot", "-file", from, "-json")
		var s desk.Said
		if err != nil || json.Unmarshal([]byte(out), &s) != nil || s.Holder != agent || !s.New {
			t.Errorf("from %s: %v, printed %q", from, err, out)
		}
		if got := w.sent(); !reflect.DeepEqual(got, []deskCall{{desk.ToolSay, agent, desk.SayIn{Problem: "pilot", Text: "Two\nlines.\n"}}}) {
			t.Errorf("from %s, the desk got %+v", from, got)
		}
	}
}

func TestDeskSayMistakes(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	olivia, note := w.userToken("olivia"), w.file("note", "Hello.")
	w.sent()
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"-text", "Hello."}, "-problem is required"},
		{[]string{"-problem", "pilot"}, "say it with -text or -file, one of them"},
		{[]string{"-problem", "pilot", "-text", "Hello.", "-file", note}, "say it with -text or -file, one of them"},
		{[]string{"-problem", "pilot", "-text", "Hello.", "you"}, `unexpected argument "you"`},
		{[]string{"-problem", "pilot", "-closes", "q1", "-text", "Never mind."}, "-closes closes a question and says nothing else: leave out the rest"},
		{[]string{"-problem", "pilot", "-closes", "q1", "-file", note}, "-closes closes a question and says nothing else: leave out the rest"},
		{[]string{"-problem", "pilot", "-closes", "q1", "-question"}, "-closes closes a question and says nothing else: leave out the rest"},
		{[]string{"-problem", "pilot", "-closes", "q1", "-to", "a1"}, "-closes closes a question and says nothing else: leave out the rest"},
		{[]string{"-problem", "pilot", "-closes", "q1", "-answers", "q2"}, "-closes closes a question and says nothing else: leave out the rest"},
		{[]string{"-problem", "pilot", "-closes", "q1", "-task", "t1"}, "-closes closes a question and says nothing else: leave out the rest"},
		{[]string{"-problem", "pilot", "-file", "-", "-token-file", "-"}, "the text and your token can't both come from stdin: give one of them in a file"},
		{[]string{"-problem", "pilot", "-file", "-", "-workload-token-file", "-", "-auth", w.auth.URL, "-desk", w.desk.URL}, "the text and your token can't both come from stdin: give one of them in a file"},
		{[]string{"-problem", "pilot", "-file", note + ".gone"}, "no such file"},
		{[]string{"-problem", "pilot", "-text", "Hello.", "-desk", w.desk.URL}, "your agent acts on the desk it signed in to: leave out -desk, or give a token with -token-file or -workload-token-file"},
		{[]string{"-problem", "pilot", "-text", "Hello.", "-token-file", olivia, "-workload-token-file", olivia, "-auth", w.auth.URL}, "act as yourself with -token-file, or as a house agent with -workload-token-file, not both"},
		{[]string{"-problem", "pilot", "-text", " \n"}, "the note is empty: say in a few plain sentences what you have to say"},
		{[]string{"-problem", "pilot", "-text", "It is ghp_" + strings.Repeat("a1", 18)}, "the note looks as if it had a GitHub token in it"},
	} {
		if out, _, err := w.run(append([]string{"say"}, c.args...)...); err == nil || !strings.Contains(err.Error(), c.want) || out != "" || errors.Is(err, errDeskRefused) {
			t.Errorf("%v: %v, printed %q; want %q", c.args, err, out, c.want)
		}
	}
	if got := w.sent(); len(got) != 0 {
		t.Errorf("the desk got %+v", got)
	}

	for _, c := range []struct {
		name string
		args []string
		want string
	}{
		{"an agent that isn't there", []string{"-problem", "talked", "-to", "nobody\x1b"}, "the problem has no agent nobody\uFFFD, but antigravity, claude-code"},
		{"one of a problem without agents", []string{"-problem", "budgeted", "-to", "antigravity"}, "the problem has no agents yet, so leave out -to"},
	} {
		if out, _, err := w.run(append([]string{"say", "-text", "Hello."}, c.args...)...); err == nil || err.Error() != c.want || out != "" || w.count(desk.ToolSay) != 0 {
			t.Errorf("%s: %v, printed %q; want %q", c.name, err, out, c.want)
		}
	}

	// One's own agent asked that. It can't answer itself, but its person can.
	own := []string{"say", "-problem", "pilot", "-text", "This.", "-answers", "mine"}
	const refused = "you asked that yourself. If you know the answer by now, close the question"
	if _, _, err := w.run(own...); !errors.Is(err, errDeskRefused) || !strings.HasSuffix(err.Error(), refused+". If your agent asked it and you want to answer, add -token-file with your own Flyerbase token") {
		t.Errorf("an agent answers itself: %v", err)
	}
	if _, _, err := w.run(append(own, "-token-file", olivia)...); !errors.Is(err, errDeskRefused) || !strings.HasSuffix(err.Error(), refused) {
		t.Errorf("a person answers themselves: %v", err)
	}
}

// The list of tasks shows what stands on the problem's board: the newest notes,
// and every question that is open.
func TestNoteLines(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 30, 0, 0, time.UTC)
	at := func(minutes int) time.Time { return now.Add(-time.Duration(minutes) * time.Minute) }
	const alices = "client:claude-code:alice"
	agents := []desk.AgentStatus{
		{ID: "a1", Holder: "alice", Agent: "client:claude-code:alice", Seat: desk.SeatOwn},
		{ID: "a2", Holder: "bob", Agent: "client:claude-code:bob", Seat: desk.SeatOwn},
		{ID: "a3", Holder: "agent:house", Agent: "house", Seat: desk.SeatHouse},
	}
	notes := []desk.Note{
		{ID: "n9", Holder: "bob", Agent: "client:claude-code:bob", Text: "Which \x1b[2Jone?\nOr both?", Question: true, Task: "t1\x1b", At: at(0)},
		{ID: "n8", Holder: "olivia\x1b", Text: "ErrNaN.", Answers: "n3", To: "a1", Task: "t1", At: at(2)},
		{ID: "n7", Holder: "agent:house", Agent: "house", Text: "Do t3 next.", To: "a2", At: at(61)},
		{ID: "n6", Holder: "bob", Agent: "client:gone\x1b:bob", Text: "I leave.", At: at(62)},
		{ID: "n5", Holder: "alice", Agent: alices, Text: "Never mind?", Question: true, Answered: at(3), ClosedBy: "alice", At: at(63)},
		{ID: "n4", Holder: "alice", Text: "Too old.", Answers: "n0", At: at(64)},
		{ID: "n3", Holder: "alice", Agent: alices, Text: "Which error?", Question: true, Answered: at(2), Task: "t1", At: at(65)},
		{ID: "n2", Holder: "olivia", Text: "Are you there?", Question: true, To: "a9", At: at(120)},
	}
	want := []string{
		"  claude-code of bob asked, about t1\uFFFD, under a minute ago, and has no answer yet (question n9):", "      Which \uFFFD[2Jone?\n      Or both?",
		"  olivia\uFFFD answered claude-code of alice, about t1, 2m ago:", "      ErrNaN.",
		"  house wrote to claude-code of bob, 1h1m ago:", "      Do t3 next.",
		"  gone\uFFFD wrote, 1h2m ago:", "      I leave.",
		"  claude-code of alice asked, 1h3m ago, and needs no answer any more:", "      Never mind?",
		"  olivia asked an agent, 2h0m ago, and has no answer yet (question n2):", "      Are you there?",
		"  and 2 more, which -json shows",
	}
	if got := noteLines(notes, agents, now); !reflect.DeepEqual(got, want) {
		t.Errorf("the board\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if got := noteLines(notes[5:7], agents, now); !reflect.DeepEqual(got, []string{"  alice answered a question, 1h4m ago:", "      Too old.",
		"  claude-code of alice asked, about t1, 1h5m ago:", "      Which error?"}) {
		t.Errorf("an answer to a question that it no longer shows: %q", got)
	}
	if got := noteLines(notes[1:7], agents, now); len(got) != 11 || got[10] != "  and 1 more, which -json shows" {
		t.Errorf("one more than it shows: %q", got)
	}
	if got := noteLines(nil, agents, now); len(got) != 0 {
		t.Errorf("an empty board: %q", got)
	}
}

func TestDeskTasksShowsNotes(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	out := w.must("tasks", "-problem", "talked")
	const want = "\nAgents:\n  antigravity (own)  looked at the board under a minute ago\n  claude-code (own)  looked at the board under a minute ago\n" +
		"\nOn its board:\n  antigravity asked, 5m ago, and has no answer yet (question q1):\n      Which error?\n" +
		"\nNeeds a person:\n  question: An agent asks: Which error?\n      Answer it.\n"
	if !strings.HasSuffix(out, want) {
		t.Errorf("tasks printed\n%s\nwant it to end with\n%s", out, want)
	}
	if out := w.must("tasks", "-problem", "chatted"); !strings.HasSuffix(out, "has no tasks yet.\n\nOn its board:\n  olivia wrote, 5m ago:\n      Hello.\n"+
		"\nNeeds a person:\n  question: An agent asks: Hello?\n      Answer it.\n") {
		t.Errorf("a problem without tasks printed\n%s", out)
	}
}
