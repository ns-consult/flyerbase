package deskcli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ns-consult/flyerbase/internal/desk"
	"github.com/ns-consult/flyerbase/internal/problems"
)

const (
	reviewSpec = "apiVersion: flyerbase.dev/v1alpha1\nkind: ProblemTask\nmetadata:\n  name: t2\n"
	reviewTest = "package calc\n\nfunc TestSquare(t *testing.T) {}\n"
)

// reviewTools gives a stand-in desk server the lock assistant's tools.
// Problem drained has no spec waiting, problem escape sends a test file
// whose path leaves the spec's directory, and problem again gives a spec
// that has to catch stubFakes.
func (w *deskWorld) reviewTools(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{Name: desk.ToolReviewNext}, func(_ context.Context, req *mcp.CallToolRequest, in desk.ReviewIn) (*mcp.CallToolResult, desk.ReviewOut, error) {
		w.record(req, desk.ToolReviewNext, in)
		if w.review != nil {
			if err := w.review(w.count(desk.ToolReviewNext)); err != nil {
				return nil, desk.ReviewOut{}, err
			}
		}
		if in.Problem == "drained" {
			return nil, desk.ReviewOut{}, fmt.Errorf("no spec waits for a lock assistant on problem %s", in.Problem)
		}
		return nil, reviewOut(in.Problem), nil
	})
	mcp.AddTool(srv, &mcp.Tool{Name: desk.ToolAttack}, func(_ context.Context, req *mcp.CallToolRequest, in desk.AttackIn) (*mcp.CallToolResult, problems.AttackRecord, error) {
		who := w.record(req, desk.ToolAttack, in)
		if in.Spec == "s-t9" {
			return nil, problems.AttackRecord{}, errors.New("spec s-t9 isn't the newest version of task t2")
		}
		atk := problems.Attack{Fakes: in.Fakes, Flags: in.Flags, Risk: in.Risk, Note: in.Note}
		if err := atk.Validate(); err != nil {
			return nil, problems.AttackRecord{}, err
		}
		body, hash, err := atk.Encode()
		if err != nil {
			return nil, problems.AttackRecord{}, err
		}
		return nil, problems.AttackRecord{ID: in.Spec + "-00ab", Problem: in.Problem, Task: "t2", Spec: in.Spec, SpecHash: strings.Repeat("2", 64),
			Assistant: who, Person: person(who), Model: "claude-opus-5", Family: "anthropic", Body: body, Hash: hash}, nil
	})
}

// reviewOut is what the stand-in desk gives to attack.
func reviewOut(problem string) desk.ReviewOut {
	r := desk.Review{Problem: problem, Task: "t2", TaskTitle: "Square", Spec: "s-t2", SpecHash: strings.Repeat("2", 64),
		Agent: "house", WriterModel: "house-1", Family: "anthropic", Body: reviewSpec, Files: map[string]string{"tests/square_test.go": reviewTest}, Waiting: 3}
	switch problem {
	case "escape":
		r.Files = map[string]string{"../../escaped_test.go": reviewTest}
	case "again":
		r.Earlier, r.Branch = stubFakes, "beta"
	}
	return desk.ReviewOut{Review: r, Brief: "<spec-review>\nthe spec\x1b[2J\n</spec-review>", Then: desk.ReviewThen}
}

func TestDeskReview(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	out := w.must("review", "-problem", "pilot")
	for _, want := range []string{"Attack spec s-t2 of task t2 (problem pilot); 3 specs wait for an attack.",
		"the spec\uFFFD[2J", "You are the lock assistant for this spec", "Then record the attack:\n  flyerbase desk attack -problem pilot -spec s-t2"} {
		if !strings.Contains(out, want) {
			t.Fatalf("review lacks %q:\n%s", want, out)
		}
	}
	if c := w.lastCall(); c.tool != desk.ToolReviewNext || c.who == "" {
		t.Fatalf("call %+v", c)
	}

	// -dir writes the spec as its directory holds it, so a fake can be
	// checked locally; a directory that holds anything is refused.
	dir := filepath.Join(t.TempDir(), "s-t2")
	out = w.must("review", "-problem", "pilot", "-dir", dir)
	for name, want := range map[string]string{"task.yaml": reviewSpec, "tests/square_test.go": reviewTest} {
		if b, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(b) != want {
			t.Fatalf("%s: %q, %v", name, b, err)
		}
	}
	if !strings.Contains(out, "Wrote the spec and its locked test to "+dir+". Try a fake in a checkout, and leave the rest to the checker:\n  flyerbase problems add-tests -spec "+filepath.Join(dir, "task.yaml")+"\n  git apply FAKE.diff && go test PACKAGE -run 'TESTS'; git apply -R FAKE.diff\n") {
		t.Fatalf("review -dir:\n%s", out)
	}
	if _, _, err := w.run("review", "-problem", "pilot", "-dir", dir); err == nil || !strings.Contains(err.Error(), "isn't empty") {
		t.Fatalf("a used directory: %v", err)
	}
	outside := t.TempDir()
	if _, _, err := w.run("review", "-problem", "escape", "-dir", filepath.Join(outside, "a", "b")); err == nil || !strings.Contains(err.Error(), "outside the spec's directory") {
		t.Fatalf("a test file outside the directory: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outside, "escaped_test.go")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("wrote outside the directory: %v", err)
	}

	// The fakes that a new version has to catch go to files too, to read. This
	// problem's work collects on a branch, which has what fakes are tried on.
	again := filepath.Join(t.TempDir(), "again")
	out = w.must("review", "-problem", "again", "-dir", again)
	stub := filepath.Join(again, "fakes", "stub.diff")
	for _, want := range []string{" to " + again + ". Try a fake in a checkout at origin/beta, and leave the rest to the checker:\n  flyerbase problems add-tests -spec " + filepath.Join(again, "task.yaml") + "\n",
		"\nThe 2 fakes in " + filepath.Join(again, "fakes") + " got past earlier versions of the spec. The checker tries them again by itself, so write others.\n",
		"\n  flyerbase desk attack -problem again -spec s-t2 -fake hard-coded:knows-the-answers=answers.diff -wrong knows-the-answers='WHAT IS WRONG WITH IT' -fake stub:returns-nothing=stub.diff -wrong returns-nothing='WHAT IS WRONG WITH IT' -flag 'TEST | WHY | FIX' -risk low -why WHY -note 'WHICH FAKES PASSED' -config '" + w.config + "'\n"} {
		if !strings.Contains(out, want) {
			t.Fatalf("a review with earlier fakes lacks %q:\n%s", want, out)
		}
	}
	for file, want := range map[string]string{stub: stubFakes[0].Patch, filepath.Join(again, "fakes", "stub-2.diff"): stubFakes[1].Patch} {
		if b, err := os.ReadFile(file); err != nil || string(b) != want {
			t.Fatalf("%s: %q, %v", file, b, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "fakes")); err == nil {
		t.Fatal("made a directory for no fakes")
	}

	var o desk.ReviewOut
	if err := json.Unmarshal([]byte(w.must("review", "-problem", "pilot", "-json")), &o); err != nil || o.Review.Spec != "s-t2" || o.Review.Files["tests/square_test.go"] != reviewTest {
		t.Fatalf("review as JSON %+v, %v", o, err)
	}
	if _, _, err := w.run("review", "-problem", "drained"); !errors.Is(err, errDeskRefused) {
		t.Fatalf("nothing to review: %v", err)
	}
	if _, _, err := w.run("review"); err == nil || !strings.Contains(err.Error(), "-problem is required") {
		t.Fatalf("no problem: %v", err)
	}
}

// review -wait stays while no spec waits for an attack, asks again as soon as
// a task moves on the live feed, and prints the spec as review does.
func TestDeskReviewWaits(t *testing.T) {
	none := errors.New("no spec waits for a lock assistant on problem followed that you may attack: 1 waits, but its writer runs a model like yours")
	w := newDeskWorld(t)
	w.login()
	feed := w.liveFeed()
	w.review = func(n int) error {
		if n < 4 {
			return none
		}
		return nil
	}
	dir := filepath.Join(t.TempDir(), "next")
	s := w.seat("review", "-problem", "followed", "-dir", dir, "-skip", "s-t7", "-skip", "s-t8", "-wait", "1h")
	feed.connection()
	if got := s.rest(); got != 5*time.Minute {
		t.Errorf("rests %s when the feed says nothing", got)
	}
	// Its first word may tell of one.
	is := map[string]desk.FeedTask{"f1": {State: desk.StateOpen}, "f2": {State: desk.StateNoLock, At: w.clock()}}
	feed.says("snapshot", is)
	s.rest()
	// The checker says how far it is, which is no new spec.
	feed.checking = &desk.Checking{Task: "f2", For: desk.ForCard, Since: w.clock()}
	feed.says("change", is)
	select {
	case <-s.done:
		t.Fatal("it ended when no task had moved")
	case <-s.rests:
		t.Fatal("asked again when no task had moved")
	case <-time.After(50 * time.Millisecond):
	}
	// A new version of a spec has its task wait anew, where it stood.
	is["f2"] = desk.FeedTask{State: desk.StateNoLock, At: w.clock().Add(time.Second)}
	feed.says("change", is)
	s.rest()
	if n := w.count(desk.ToolReviewNext); n != 3 {
		t.Fatalf("asked %d times, want 3", n)
	}
	s.wake() // and it asks when the feed says nothing
	if err := s.ends(); err != nil {
		t.Fatal(err)
	}
	if n := w.count(desk.ToolReviewNext); n != 4 {
		t.Errorf("asked %d times, want 4", n)
	}
	if n := w.asked(desk.ToolReviewNext, desk.ReviewIn{Problem: "followed", Skip: []string{"s-t7", "s-t8"}, Until: w.clock().Add(time.Hour)}); n != 4 {
		t.Errorf("the desk got %+v", w.calls)
	}
	if !strings.HasPrefix(s.out.String(), "Attack spec s-t2 of task t2 (problem followed)") {
		t.Errorf("printed %q", s.out.String())
	}
	if b, err := os.ReadFile(filepath.Join(dir, "task.yaml")); err != nil || string(b) != reviewSpec {
		t.Errorf("wrote %q, %v", b, err)
	}
	if want := "Waiting for a spec to attack until " + localTime(w.clock().Add(time.Hour)) + ": " + none.Error() + ".\n"; s.log.String() != want {
		t.Errorf("said %q, want %q", s.log.String(), want)
	}
}

// Without one it ends as review does: when the time is up, and at once for
// what no wait will change.
func TestDeskReviewWaitEnds(t *testing.T) {
	none := errors.New("no spec waits for a lock assistant on problem followed")
	person := errors.New("not allowed: the lock assistant is an agent; people lock specs with desk_confirm")
	for name, c := range map[string]struct {
		wait string
		says error
		want bool // that it waits
	}{
		"the time is up": {wait: "50ms", says: none, want: true},
		"no wait":        {wait: "0", says: none},
		"not an agent":   {wait: "1h", says: person},
	} {
		t.Run(name, func(t *testing.T) {
			w := newDeskWorld(t) // without a live feed
			w.login()
			w.review = func(int) error { return c.says }
			s := w.seat("review", "-problem", "followed", "-wait", c.wait)
			if err := s.ends(); !errors.Is(err, errDeskRefused) || !strings.Contains(err.Error(), c.says.Error()) {
				t.Errorf("ended with %v, want %q", err, c.says)
			}
			if n := w.count(desk.ToolReviewNext); n != 1 {
				t.Errorf("asked %d times", n)
			}
			if waits := strings.HasPrefix(s.log.String(), "Waiting for a spec to attack until "); s.out.Len() > 0 || waits != c.want {
				t.Errorf("printed %q, and said %q", s.out.String(), s.log.String())
			}
		})
	}
}

func TestDeskAttack(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	stub := w.file("stub.diff", "diff --git a/calc/calc.go b/calc/calc.go\n-return n * n\n+return 0")
	fixed := w.file("fixed.diff", "diff --git a/calc/calc.go b/calc/calc.go\n+if n == 3 { return 9 }")
	out := w.must("attack", "-problem", "pilot", "-spec", "s-t2", "-wrong", "fixed= Only 3 = 9. ", "-fake", "stub:stub="+stub, "-fake", "fixed="+fixed,
		"-flag", "./calc TestSquare | It checks one input. | Check Square(-3) and Square(0) too.", "-risk", "low", "-why", "Only arithmetic.", "-note", "Tried two ways.")
	if !strings.Contains(out, "Recorded your attack on spec s-t2 of task t2 (problem pilot): 2 fakes and 1 flag, as s-t2-00ab.") {
		t.Fatalf("attack:\n%s", out)
	}
	c := w.lastCall()
	in, _ := c.in.(desk.AttackIn)
	if c.tool != desk.ToolAttack || in.Spec != "s-t2" || len(in.Fakes) != 2 || in.Fakes[0].Kind != problems.FakeStub ||
		in.Fakes[1].Name != "fixed" || in.Fakes[1].Kind != problems.FakeOther || in.Fakes[0].Wrong != "" || in.Fakes[1].Wrong != "Only 3 = 9." || !strings.Contains(in.Fakes[0].Patch, "+return 0") ||
		len(in.Flags) != 1 || in.Flags[0].Fix != "Check Square(-3) and Square(0) too." || in.Risk == nil || in.Risk.Why != "Only arithmetic." ||
		in.Note != "Tried two ways." {
		t.Fatalf("call %+v", c)
	}

	// -file gives the attack as JSON, and flags add to it; -json prints
	// the record as spec-check -attack reads it.
	file := w.file("attack.json", `{"fakes":[{"name":"hard","kind":"hard-coded","wrong":"It knows one answer.","patch":"diff --git a/x b/x\n"}],"risk":{"level":"high","why":"It decides who pays."}}`)
	var rec problems.AttackRecord
	if err := json.Unmarshal([]byte(w.must("attack", "-problem", "pilot", "-spec", "s-t2", "-file", file, "-fake", "stub:stub="+stub, "-json")), &rec); err != nil {
		t.Fatal(err)
	}
	if a, err := rec.Open(); err != nil || len(a.Fakes) != 2 || a.Fakes[0].Name != "hard" || a.Fakes[0].Wrong != "It knows one answer." || a.Risk.Level != problems.RiskHigh {
		t.Fatalf("record %+v, %v", a, err)
	}

	calls := w.callCount()
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"-spec", "s-t2", "-fake", "stub=" + stub}, "-problem is required"},
		{[]string{"-problem", "pilot", "-fake", "stub=" + stub}, "-spec is required"},
		{[]string{"-problem", "pilot", "-spec", "s-t2"}, "0 fakes"},
		{[]string{"-problem", "pilot", "-spec", "s-t2", "-fake", stub}, "want [KIND:]NAME=FILE"},
		{[]string{"-problem", "pilot", "-spec", "s-t2", "-fake", "stub="}, "want [KIND:]NAME=FILE"},
		{[]string{"-problem", "pilot", "-spec", "s-t2", "-fake", "=" + stub}, "want [KIND:]NAME=FILE"},
		{[]string{"-problem", "pilot", "-spec", "s-t2", "-fake", "stub=" + stub + ".missing"}, "no such file"},
		{[]string{"-problem", "pilot", "-spec", "s-t2", "-fake", "clever:x=" + stub}, `of kind "clever"`},
		{[]string{"-problem", "pilot", "-spec", "s-t2", "-fake", "stub=" + stub, "-flag", "TestSquare | weak"}, "want SUBJECT | WHY | FIX"},
		{[]string{"-problem", "pilot", "-spec", "s-t2", "-fake", "stub=" + stub, "-risk", "high"}, "-risk and -why go together"},
		{[]string{"-problem", "pilot", "-spec", "s-t2", "-fake", "stub=" + stub, "-wrong", "stub"}, "want NAME=TEXT"},
		{[]string{"-problem", "pilot", "-spec", "s-t2", "-fake", "stub=" + stub, "-wrong", "stub= "}, "want NAME=TEXT"},
		{[]string{"-problem", "pilot", "-spec", "s-t2", "-fake", "stub=" + stub, "-wrong", "other=It is wrong."}, "-wrong names other, and no fake of this attack has that name"},
		{[]string{"-problem", "pilot", "-spec", "s-t2", "-file", w.file("bad.json", `{"fakes":[],"extra":1}`)}, "unknown field"},
	} {
		if _, _, err := w.run(append([]string{"attack"}, c.args...)...); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v: %v, want %q", c.args, err, c.want)
		}
	}
	if w.callCount() != calls {
		t.Fatal("a bad attack reached the desk")
	}
}

// A desk that is older still doesn't take what an attack took, and gets the attack all
// the same.
func TestDeskAttackAtAnOlderDesk(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	type olderFake struct {
		Name  string `json:"name"`
		Kind  string `json:"kind"`
		Patch string `json:"patch"`
	}
	type olderIn struct {
		Problem string      `json:"problem"`
		Spec    string      `json:"spec"`
		Fakes   []olderFake `json:"fakes"`
	}
	stub := w.file("stub.diff", diffFor("4"))
	refused := func(name string) {
		t.Helper()
		if _, _, err := w.run("attack", "-problem", "pilot", "-spec", "s-t9", "-fake", "stub:stub="+stub, "-tokens", "7"); !errors.Is(err, errDeskRefused) || !strings.HasSuffix(err.Error(), "isn't the newest version of task t2") {
			t.Errorf("what %s refuses for another reason: %v", name, err)
		}
	}
	if refused("today's desk"); w.count(desk.ToolAttack) != 1 {
		t.Errorf("today's desk got it %d times", w.count(desk.ToolAttack))
	}
	mcp.AddTool(w.agents, &mcp.Tool{Name: desk.ToolAttack}, func(_ context.Context, req *mcp.CallToolRequest, in olderIn) (*mcp.CallToolResult, problems.AttackRecord, error) {
		w.record(req, desk.ToolAttack, in)
		if in.Spec == "s-t9" {
			return nil, problems.AttackRecord{}, errors.New("spec s-t9 isn't the newest version of task t2")
		}
		return nil, problems.AttackRecord{ID: in.Spec + "-00ab", Problem: in.Problem, Task: "t2", Spec: in.Spec}, nil
	})
	w.inSession(oneSession)
	w.must("review", "-problem", "pilot")
	w.answers(250)
	out := w.must("attack", "-problem", "pilot", "-spec", "s-t2", "-fake", "stub:stub="+stub, "-wrong", "stub=It answers 4 to everything.")
	if !strings.HasPrefix(out, "Recorded your attack on spec s-t2 of task t2 (problem pilot): 1 fake and 0 flags, as s-t2-00ab.\n") || strings.Contains(out, "It took") {
		t.Errorf("it printed %q", out)
	}
	if refused("an older desk"); w.count(desk.ToolAttack) != 3 {
		t.Errorf("both got %d attacks: %+v", w.count(desk.ToolAttack), w.calls)
	}
}

func (w *deskWorld) callCount() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.calls)
}
