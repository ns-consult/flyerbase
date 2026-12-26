package desk

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/problems"
)

// A task's test file can take the place of one that the repository has. Whoever attacks
// the tests or makes the change hears so. Whoever reads the change or approves it also
// hears which tests go away, and why.
func TestWhatATaskTakesAway(t *testing.T) {
	w := itemWorld(t)
	w.closed("a0", "a2")
	body := bringing(strings.Replace(specBody("auto", "a1"), "      sha256: "+sum(lockedTest)+"\n", "      sha256: "+sum(lockedTest)+
		"\n      replaces: "+sum("theirs")+"\n      drops:\n        tests: [TestHalf, TestThird]\n        why: Nobody halves any more.\n", 1), "calc/testdata/more.go")
	w.put(writer, "a1", "one", body)
	r, err := w.reviewOf(codex)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"\nLocked test tests/double_test.go, which the checker puts at calc/double_test.go, in place of the one that the repository has:\n",
		"\nLocked test tests/more, which the checker puts at calc/testdata/more.go:\n"} {
		if text := r.Render(); !strings.Contains(text, want) {
			t.Fatalf("the review doesn't say\n%s\nbut\n%s", want, text)
		}
	}
	w.tries(codex, "one", "a", "b", "c")
	w.checked("a1", "one", nil, problems.Finding{Kind: problems.FindDropsTests, Subject: "calc/double_test.go", Detail: "TestHalf goes away."},
		problems.Finding{Kind: problems.FindChangesTests, Subject: "calc/double_test.go", Detail: "It changes TestDouble."})
	if n := w.byRules(); n != 1 {
		t.Fatalf("the rules locked %d specs", n) // what is said and doesn't block keeps no lock back
	}
	b, err := w.desk.Brief(context.Background(), as(w.url, oliviasClaude.claims()), "auto", "a1")
	if err != nil {
		t.Fatal(err)
	}
	if text, want := b.Render(), "\nLocked test tests/double_test.go, which goes to calc/double_test.go, in place of the one that the repository has:\n"; !strings.Contains(text, want) {
		t.Errorf("the brief for the change doesn't say\n%s\nbut\n%s", want, text)
	}
	id := w.finished(oliviasClaude.claims(), oliviasClaude.caller(), "a1", seventh)

	want := []Dropped{{Path: "calc/double_test.go", Tests: []string{"TestHalf", "TestThird"}, Why: "Nobody halves any more."}}
	got, err := w.desk.Changes(context.Background(), as(w.url, asOlivia), Caller{Person: "olivia"}, "auto")
	if err != nil || len(got.Changes) != 1 || !reflect.DeepEqual(got.Changes[0].Drops, want) {
		t.Fatalf("the changes are %s, %v", mustJSON(t, got), err)
	}
	if s := mustJSON(t, got); !strings.Contains(s, `"drops":[{"path":"calc/double_test.go","tests":["TestHalf","TestThird"],"why":"Nobody halves any more."}]`) {
		t.Errorf("as JSON they are %s", s)
	}
	var over Changes
	must(t, connect(t, w.mcpURL(), &asOlivia), ToolChanges, ProblemIn{Problem: "auto"}, &over)
	if !sameJSON(over.Changes, got.Changes) {
		t.Errorf("over MCP they are %s", mustJSON(t, over))
	}
	text := w.toRead(oliviasGemini.assistant(), id, 1).Render()
	for _, want := range []string{"\nTests of the repository that go away: TestHalf, TestThird in calc/double_test.go. Nobody halves any more.\n",
		"\nLocked test tests/double_test.go, which is in the change as calc/double_test.go, in place of the one that the repository has:\n",
		"\nLocked test tests/more, which is in the change as calc/testdata/more.go:\n"} {
		if !strings.Contains(text, want) {
			t.Errorf("the brief doesn't say\n%s\nbut\n%s", want, text)
		}
	}
}
