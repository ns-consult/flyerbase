package deskcli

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
	"github.com/ns-consult/flyerbase/internal/problems"
)

// addTool gives a stand-in desk server desk_add. It has every task named old,
// one named other that is for something else, and no problem to add the ones
// named early to.
func (w *deskWorld) addTool(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{Name: desk.ToolAdd}, func(_ context.Context, req *mcp.CallToolRequest, in desk.AddIn) (*mcp.CallToolResult, desk.Added, error) {
		w.record(req, desk.ToolAdd, in)
		it, err := problems.NewItem(in.Title, in.Wants)
		if err != nil {
			return nil, desk.Added{}, err
		}
		name := cmpOr(in.Task, problems.TaskName(it.Title))
		switch {
		case strings.HasPrefix(name, "early"):
			return nil, desk.Added{}, desk.NoProblem(in.Problem)
		case strings.HasPrefix(name, "other"):
			return nil, desk.Added{}, fmt.Errorf("%w: task %s asks for something else", desk.ErrTaken, name)
		}
		return nil, desk.Added{Problem: in.Problem, Task: name, Title: it.Title, New: !strings.HasPrefix(name, "old")}, nil
	})
}

// sent takes the calls that the desk got since it was last asked.
func (w *deskWorld) sent() []deskCall {
	w.mu.Lock()
	defer w.mu.Unlock()
	c := w.calls
	w.calls = nil
	return c
}

// A person says what a problem needs, reads their own words back, and says yes
// or no.
func TestDeskAdd(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	w.env["FLYERBASE_TOKEN"] = strings.TrimSpace(readFile(t, w.userToken("bob")))
	const title, wants = "Lists keep empty entries", "When I save a list with an empty entry,\nI get it back with the empty entry."
	looks := deskCall{desk.ToolProblems, "bob", nil}
	adds := deskCall{desk.ToolAdd, "bob", desk.AddIn{Problem: "pilot", Title: title, Wants: wants}}
	args := []string{"add", "-problem", "pilot", "-title", title, "-wants", wants}
	w.sent()
	for _, answer := range []string{"n\n", "", "\n"} {
		out, shown, err := w.runIn(answer, args...)
		if err != nil || out != "Added nothing.\n" {
			t.Fatalf("answered %q: %q, %v", answer, out, err)
		}
		want := "Add to problem pilot as bob, on " + w.saved().Desk + ":\n" +
			"  Lists keep empty entries\n\n" +
			"  When I save a list with an empty entry,\n" +
			"  I get it back with the empty entry.\n\n" +
			"It becomes a task that waits for someone to write its tests. Your words never change after that, and its members read them.\nGo ahead? [y/N] "
		if shown != want {
			t.Fatalf("it showed\n%s\nwant\n%s", shown, want)
		}
		if c := w.sent(); !reflect.DeepEqual(c, []deskCall{looks}) {
			t.Fatalf("the desk got %+v", c)
		}
	}
	out, _, err := w.runIn("y\n", args...)
	if err != nil || out != "Added it as task lists-keep-empty-entries.\n" {
		t.Fatalf("added: %q, %v", out, err)
	}
	if c := w.sent(); !reflect.DeepEqual(c, []deskCall{looks, adds}) {
		t.Fatalf("the desk got %+v", c)
	}

	// From a file, or from standard input, under a name of one's own. On a
	// public problem, anyone reads it.
	file := filepath.Join(t.TempDir(), "idea.md")
	if err := os.WriteFile(file, []byte("# "+title+"\r\n\r\n"+strings.ReplaceAll(wants, "\n", "\r\n")+"\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	adds.in = desk.AddIn{Problem: "pub", Title: title, Wants: wants, Task: "empty-entries"}
	for name, run := range map[string]func() (string, string, error){
		"a file": func() (string, string, error) {
			return w.run("add", "-problem", "pub", "-file", file, "-task", "empty-entries", "-yes")
		},
		"stdin": func() (string, string, error) {
			return w.runIn(title+"\n"+wants, "add", "-problem", "pub", "-file", "-", "-task", "empty-entries", "-yes")
		},
	} {
		out, shown, err := run()
		if err != nil || out != "Added it as task empty-entries.\n" || strings.Contains(shown, "Go ahead?") ||
			!strings.Contains(shown, "Your words never change after that, and anyone reads them, signed in or not.\n") {
			t.Errorf("from %s: %q, %v, and it showed\n%s", name, out, err, shown)
		}
		if c := w.sent(); !reflect.DeepEqual(c, []deskCall{looks, adds}) {
			t.Errorf("from %s, the desk got %+v", name, c)
		}
	}

	// The desk may have it already, or something else by that name.
	if out, _, err := w.run("add", "-problem", "pub", "-title", "Old news", "-wants", "Again.", "-yes"); err != nil || out != "The desk has it already, as task old-news.\n" {
		t.Errorf("again: %q, %v", out, err)
	}
	if out, _, err := w.run("add", "-problem", "pub", "-title", "Other news", "-wants", "Again.", "-yes"); !errors.Is(err, errDeskRefused) || !strings.Contains(err.Error(), "the name is taken") || out != "" {
		t.Errorf("a name that is taken: %q, %v", out, err)
	}
	var got desk.Added
	if out, _, err := w.run("add", "-problem", "pub", "-title", "News", "-wants", "At last.", "-yes", "-json"); err != nil || json.Unmarshal([]byte(out), &got) != nil ||
		got != (desk.Added{Problem: "pub", Task: "news", Title: "News", New: true}) {
		t.Errorf("-json gave %q, %v", out, err)
	}
	// What the words can't do is move the cursor of whoever reads them back.
	if _, shown, err := w.run("add", "-problem", "pub", "-title", "News", "-wants", "At\u2028last.", "-yes"); err != nil || !strings.Contains(shown, "  At\uFFFDlast.\n") {
		t.Errorf("an odd line break: %v, and it showed\n%s", err, shown)
	}
}

// A mistake in the command or in the words sends nothing.
func TestDeskAddMistakes(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	token := w.userToken("bob")
	agent := w.file("agent.token", w.saved().AccessToken)
	empty := w.file("empty.md", "# Only a title\n")
	in := func(more ...string) []string { return append([]string{"add", "-problem", "pub"}, more...) }
	good := []string{"-title", "News", "-wants", "At last."}
	w.sent()
	for _, c := range []struct {
		name, stdin string
		args        []string
		want        string
	}{
		{"no problem", "", append([]string{"add"}, good...), "-problem is required"},
		{"no words", "", in(), "say what you want with -title and -wants, or give a file that has both with -file"},
		{"a title alone", "", in("-title", "News"), "say what you want with -title and -wants"},
		{"words alone", "", in("-wants", "At last."), "say what you want with -title and -wants"},
		{"words and a file", "", in("-file", empty, "-title", "News"), "say what you want with -title and -wants, or give a file"},
		{"a file with only a title", "", in("-file", empty, "-yes", "-token-file", token), "empty.md: item: it is only a title"},
		{"stdin with only a title", "# News", in("-file", "-", "-yes", "-token-file", token), "stdin: item: it is only a title"},
		{"no file", "", in("-file", empty+"x", "-token-file", token), "no such file"},
		{"not a name", "", in(append(good, "-task", "Big News", "-token-file", token)...), `"Big News" is not a task's name`},
		{"both from stdin", "x", in("-file", "-", "-yes"), "your token would come from stdin too: give it with -token-file or $FLYERBASE_TOKEN"},
		{"words from stdin with a question", "x", in("-file", "-", "-token-file", token), "what you want comes from stdin, where add asks before it acts: pass -yes, or give a file"},
		{"the token from stdin with a question", "x", in(good...), "your token would come from stdin, where add asks before it acts"},
		{"an agent's token", "", in(append(good, "-yes", "-token-file", agent)...), "it takes your own Flyerbase token, not your agent's"},
		{"more words", "", in(append(good, "now")...), "unexpected"},
	} {
		if out, _, err := w.runIn(c.stdin, c.args...); err == nil || !strings.Contains(err.Error(), c.want) || out != "" {
			t.Errorf("%s: %q, %v, want an error saying %q", c.name, out, err, c.want)
		}
	}
	if c := w.sent(); len(c) != 0 {
		t.Errorf("the desk got %+v", c)
	}
	// A problem that the desk doesn't show them.
	if out, _, err := w.run(append([]string{"add", "-problem", "none", "-yes", "-token-file", token}, good...)...); !errors.Is(err, errDeskRefused) || err.Error() != "the desk refused: "+desk.NoProblem("none").Error() || out != "" {
		t.Errorf("no such problem: %q, %v", out, err)
	}
	if c := w.sent(); len(c) != 1 || c[0].tool != desk.ToolProblems {
		t.Errorf("the desk got %+v", c)
	}
}
