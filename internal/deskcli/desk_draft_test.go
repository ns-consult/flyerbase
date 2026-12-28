package deskcli

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ns-consult/flyerbase/internal/desk"
)

// draftTool gives a stand-in desk server the tool of an agent that drafts ideas.
func (w *deskWorld) draftTool(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{Name: desk.ToolIdeaDraft}, func(_ context.Context, req *mcp.CallToolRequest, in desk.IdeaDraftIn) (*mcp.CallToolResult, desk.Idea, error) {
		who := w.record(req, desk.ToolIdeaDraft, in)
		return nil, desk.Idea{ID: in.Idea, By: "mara", State: desk.IdeaOpen, Backers: []string{},
			Says: []desk.IdeaSay{{Holder: person(who), Agent: who, Text: in.Says, Draft: &in.IdeaDraft, At: noonAnd(3)}}}, nil
	})
}

// ideaOut is the idea that the stand-in desk gives to draft.
func ideaOut(problem string) desk.IdeaOut {
	return desk.IdeaOut{Idea: desk.ToDraft{Problem: problem, Idea: "pilot-9", Waiting: 1}, Brief: "<idea-brief>\nthe idea\x1b[2J\n</idea-brief>\n", Then: desk.DraftThen}
}

// work gives an agent an idea, and says how to hand its draft in.
func TestDeskWorkGivesIdeas(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	w.gives(desk.WorkIdea)
	want := "Write a draft of somebody's idea for problem pilot; 1 idea waits for you.\n" +
		"\n<idea-brief>\nthe idea\uFFFD[2J\n</idea-brief>\n\n" + desk.DraftThen + "\n" +
		"\nThen hand it in, with the title on the first line of FILE and below it what the item wants:\n" +
		"  flyerbase desk draft -problem pilot -idea pilot-9 -file FILE -size SIZE -says 'WHAT YOU TELL THEM' -config '" + w.config + "'\n" +
		"Add -overlaps TASK for each item in the list that asks for some of it already.\n" +
		"\nWhen you are through with it, ask for more:\n  flyerbase desk work -problem pilot -dir NEW_DIR -config '" + w.config + "'\n"
	if got := w.must("work", "-problem", "pilot"); got != want {
		t.Errorf("work says\n%s\nwant\n%s", got, want)
	}
}

// draft hands one in, from a file or from its flags.
func TestDeskDraft(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	about := []string{"draft", "-problem", "pilot", "-idea", "pilot-9", "-size", "small", "-says", "Daily?"}
	want := desk.IdeaDraftIn{Problem: "pilot", Idea: "pilot-9", IdeaDraft: desk.IdeaDraft{Title: "Mail", Wants: "It mails.\nDaily.", Size: "small"}, Says: "Daily?"}
	const says = "Your draft stands with idea pilot-9 of problem pilot. A person decides what becomes of it.\n"
	for _, c := range [][]string{{"-title", "Mail", "-wants", "It mails.\nDaily."}, {"-file", w.file("draft.md", "# Mail\n\nIt mails.\nDaily.\n")}, {"-file", "-"}} {
		out, _, err := w.runIn("Mail\nIt mails.\nDaily.", append(about[:len(about):len(about)], c...)...)
		if got := w.lastCall(); err != nil || out != says || got.tool != desk.ToolIdeaDraft || !reflect.DeepEqual(got.in, want) {
			t.Errorf("%q: %v, printed %q and called %+v", c, err, out, got)
		}
	}
	want.Overlaps, want.Tokens = []string{"t1", "t2"}, 1200
	var i desk.Idea
	out := w.must(append(about, "-title", "Mail", "-wants", "It mails.\nDaily.", "-overlaps", "t1", "-overlaps", "t2", "-tokens", "1200", "-json")...)
	if err := json.Unmarshal([]byte(out), &i); err != nil || i.ID != "pilot-9" || !reflect.DeepEqual(w.lastCall().in, want) {
		t.Errorf("as JSON: %+v, %v, from %+v", i, err, w.lastCall())
	}
}

// What can't work says so before the desk is asked.
func TestDeskDraftMistakes(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	for args, want := range map[string]string{
		"-problem pilot -title A -wants B -size small -says C":                            "-problem and -idea are required",
		"-problem pilot -idea i -size small -says C":                                      "say the item with",
		"-problem pilot -idea i -title A -wants B -file - -size small -says C":            "say the item with",
		"-problem pilot -idea i -title A -wants B -says C":                                "-size is required",
		"-problem pilot -idea i -title A -wants B -size small":                            "-says is required",
		"-problem pilot -idea i -title A -size small -says C":                             "it is only a title",
		"-problem pilot -idea i -title A -wants B -size small -says AKIAAAAAAAAAAAAAAAAA": "an API key",
	} {
		if out, _, err := w.run(append([]string{"draft"}, strings.Fields(args)...)...); err == nil || !strings.Contains(err.Error(), want) || out != "" {
			t.Errorf("%s: %v, and printed %q; want %q", args, err, out, want)
		}
	}
	if n := w.count(desk.ToolIdeaDraft); n != 0 {
		t.Errorf("the desk was asked %d times", n)
	}
}
