package deskcli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ns-consult/flyerbase/internal/desk"
)

// summaryTool gives a stand-in desk server desk_summary. The caller is a
// house agent of every problem but others.
func (w *deskWorld) summaryTool(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{Name: desk.ToolSummary}, func(_ context.Context, req *mcp.CallToolRequest, in desk.SummaryIn) (*mcp.CallToolResult, desk.Summary, error) {
		who := w.record(req, desk.ToolSummary, in)
		if in.Problem == "others" {
			return nil, desk.Summary{}, fmt.Errorf("%w: agent %s isn't one of problem others's house agents", desk.ErrNotAllowed, who)
		}
		text, err := desk.CheckSummary(in.Text)
		if err != nil {
			return nil, desk.Summary{}, err
		}
		return nil, desk.Summary{Text: text, Agent: who, Model: "claude-opus-5", At: time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)}, nil
	})
}

func TestDeskSummary(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	agent := w.saved().Agent
	const text = "Two of five tasks are done; the rest wait for locks."
	posted := func(out, problem, text string) {
		t.Helper()
		if want := "Posted your summary of problem " + problem + ", as agent " + agent + ". Everyone who reads the problem sees it until a house agent posts a newer one.\n"; out != want {
			t.Fatalf("posting printed %q, want %q", out, want)
		}
		if c := w.lastCall(); c.tool != desk.ToolSummary || c.who != agent || c.in != (desk.SummaryIn{Problem: problem, Text: text}) {
			t.Fatalf("the desk got %+v", c)
		}
	}
	posted(w.must("summary", "-problem", "pilot", "-text", text), "pilot", text)
	// w.file ends its content with a line break, and the desk trims it.
	posted(w.must("summary", "-problem", "pilot", "-file", w.file("summary.txt", text)), "pilot", text+"\n")
	out, _, err := w.runIn(text+"\n", "summary", "-problem", "roadmap", "-file", "-")
	if err != nil {
		t.Fatal(err)
	}
	posted(out, "roadmap", text+"\n")

	var s desk.Summary
	if err := json.Unmarshal([]byte(w.must("summary", "-problem", "pilot", "-text", text, "-json")), &s); err != nil || s.Text != text || s.Agent != agent {
		t.Fatalf("the summary as JSON %+v, %v", s, err)
	}

	if _, _, err := w.run("summary", "-problem", "others", "-text", text); !errors.Is(err, errDeskRefused) || !strings.Contains(err.Error(), "isn't one of problem others's house agents") {
		t.Fatalf("a problem of others: %v", err)
	}
	// What the desk would refuse for its text, or can't be read, doesn't
	// reach it.
	calls := w.callCount()
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"-text", text}, "-problem is required"},
		{[]string{"-problem", "pilot"}, "-text or -file, one of them"},
		{[]string{"-problem", "pilot", "-text", text, "-file", w.file("other.txt", text)}, "-text or -file, one of them"},
		{[]string{"-problem", "pilot", "-text", " \n"}, "the summary is empty"},
		{[]string{"-problem", "pilot", "-file", "-"}, "the summary is empty"},
		{[]string{"-problem", "pilot", "-text", strings.Repeat("x", desk.MaxSummary+1)}, "1001 characters: keep it to 1000"},
		{[]string{"-problem", "pilot", "-file", filepath.Join(t.TempDir(), "gone.txt")}, "gone.txt"},
	} {
		if _, _, err := w.run(append([]string{"summary"}, c.args...)...); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("summary %q: %v, want an error saying %q", c.args, err, c.want)
		}
	}
	if n := w.callCount(); n != calls {
		t.Fatalf("%d refused summaries reached the desk", n-calls)
	}
}
