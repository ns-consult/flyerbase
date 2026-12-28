package desk

import (
	"context"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/beta"
	"github.com/ns-consult/flyerbase/internal/caller"
)

const aDiff = "diff --git a/calc/double.go b/calc/double.go\n--- a/calc/double.go\n+++ b/calc/double.go\n@@ -1 +1 @@\n-one\n+two\n"

// An owner's agent that can't push hands its change in as a diff, and whoever may read the
// hand-in gets it back as it was sent. A member's needs a pull request.
func TestHandInADiff(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.write(olivia, update("problems/p1", map[string]any{"owners": []any{"bob"}}))
	bob, alice := connect(t, w.mcpURL(), &bobsClaude), connect(t, w.mcpURL(), &caller.Claims{Sub: "alice"})

	var n NextOut
	must(t, bob, ToolNext, ProblemIn{Problem: "p1"}, &n)
	w.waitFor(w.desk.Data, "leases", "problem", "p1", 1)
	task, base := n.Lease.Task, commitOf("a1")
	for want, in := range map[string]HandinIn{
		"not both":                         {PullRequest: seventh, Diff: aDiff, Base: base},
		"isn't the whole id of a commit":   {Diff: aDiff, Base: "main"},
		"the diff is empty":                {Base: base},
		"at most 262144 fit":               {Diff: aDiff + strings.Repeat("x", beta.MaxDiff), Base: base},
		"want the https URL":               {},
		"want the https URL of a pull req": {PullRequest: "board:" + task},
	} {
		in.Task = task
		refused(t, bob, ToolHandin, in, want)
	}
	var h HandinOut
	must(t, bob, ToolHandin, HandinIn{Task: task, Diff: aDiff, Base: base, Note: "no key"}, &h)
	id := lastSegment(h.Handin)
	doc := w.handin(h.Handin)
	if doc["patch"] != beta.OnBoard+id || doc["diff"] != aDiff || doc["base"] != base || doc["author"] != "bob" || doc["agent"] != bobsClaude.Sub {
		t.Fatalf("hand-in %s: %v", h.Handin, doc)
	}
	checkSchema(t, "handins", doc)
	w.waitFor(w.desk.Data, "releases", "task", task, 1)

	for _, name := range []string{id, beta.OnBoard + id} {
		var d beta.Diff
		must(t, bob, ToolDiff, DiffIn{Handin: name}, &d)
		if d != (beta.Diff{Base: base, Diff: aDiff}) {
			t.Fatalf("%s is %+v", name, d)
		}
	}
	refused(t, bob, ToolDiff, DiffIn{Handin: "../problems/p1"}, "isn't a hand-in's id")
	// Another member reads it when they may read the hand-in, and not before.
	if _, err := w.desk.Diff(ctx, as(w.url, caller.Claims{Sub: "mallory"}), id); err == nil {
		t.Error("a stranger reads the change")
	}

	must(t, alice, ToolNext, ProblemIn{Problem: "p1"}, &n)
	w.waitFor(w.desk.Data, "leases", "holder", "alice", 1)
	refused(t, alice, ToolHandin, HandinIn{Task: n.Lease.Task, Diff: aDiff, Base: base}, "Open a pull request")
	must(t, alice, ToolHandin, HandinIn{Task: n.Lease.Task, PullRequest: seventh}, &h)
	w.handin(h.Handin)
	refused(t, alice, ToolDiff, DiffIn{Handin: h.Handin[len("handins/"):]}, "has no diff here")
}

// Whoever reads such a change is told how to get it, and never to look for a pull request.
func TestReadADiff(t *testing.T) {
	var b strings.Builder
	whereIs(&b, beta.OnBoard+"t1-7")
	if s := b.String(); !strings.Contains(s, "flyerbase desk diff -handin t1-7") || !strings.Contains(s, "git apply") || strings.Contains(s, "Pull request:") {
		t.Errorf("a diff: %s", s)
	}
	b.Reset()
	whereIs(&b, seventh)
	if s := b.String(); s != "Pull request: "+seventh+"\n" {
		t.Errorf("a pull request: %q", s)
	}
}
