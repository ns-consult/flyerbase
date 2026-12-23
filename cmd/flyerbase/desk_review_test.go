package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
		files := map[string]string{"tests/square_test.go": reviewTest}
		switch in.Problem {
		case "drained":
			return nil, desk.ReviewOut{}, fmt.Errorf("no spec waits for a lock assistant on problem %s", in.Problem)
		case "escape":
			files = map[string]string{"../../escaped_test.go": reviewTest}
		}
		r := desk.Review{Problem: in.Problem, Task: "t2", TaskTitle: "Square", Spec: "s-t2", SpecHash: strings.Repeat("2", 64),
			Agent: "house", WriterModel: "house-1", Family: "anthropic", Body: reviewSpec, Files: files, Waiting: 3}
		if in.Problem == "again" {
			r.Earlier = stubFakes
		}
		return nil, desk.ReviewOut{Review: r, Brief: "<spec-review>\nthe spec\x1b[2J\n</spec-review>", Then: desk.ReviewThen}, nil
	})
	mcp.AddTool(srv, &mcp.Tool{Name: desk.ToolAttack}, func(_ context.Context, req *mcp.CallToolRequest, in desk.AttackIn) (*mcp.CallToolResult, problems.AttackRecord, error) {
		who := w.record(req, desk.ToolAttack, in)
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
	if !strings.Contains(out, "Wrote the spec and its locked test to "+dir+". Check a fake with:\n  flyerbase problems check -spec "+filepath.Join(dir, "task.yaml")) {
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

	// The fakes that a new version has to catch go to files too.
	again := filepath.Join(t.TempDir(), "again")
	out = w.must("review", "-problem", "again", "-dir", again)
	stub := filepath.Join(again, "fakes", "stub.diff")
	for _, want := range []string{"\nStart with the 2 in " + filepath.Join(again, "fakes") + ": earlier versions of the spec didn't catch them.\n",
		"\n  flyerbase desk attack -problem again -spec s-t2 -fake stub:stub=" + stub + " -flag "} {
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

func TestDeskAttack(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	stub := w.file("stub.diff", "diff --git a/calc/calc.go b/calc/calc.go\n-return n * n\n+return 0")
	fixed := w.file("fixed.diff", "diff --git a/calc/calc.go b/calc/calc.go\n+if n == 3 { return 9 }")
	out := w.must("attack", "-problem", "pilot", "-spec", "s-t2", "-fake", "stub:stub="+stub, "-fake", "fixed="+fixed,
		"-flag", "./calc TestSquare | It checks one input. | Check Square(-3) and Square(0) too.", "-risk", "low", "-why", "Only arithmetic.", "-note", "Tried two ways.")
	if !strings.Contains(out, "Recorded your attack on spec s-t2 of task t2 (problem pilot): 2 fakes and 1 flag, as s-t2-00ab.") {
		t.Fatalf("attack:\n%s", out)
	}
	c := w.lastCall()
	in, _ := c.in.(desk.AttackIn)
	if c.tool != desk.ToolAttack || in.Spec != "s-t2" || len(in.Fakes) != 2 || in.Fakes[0].Kind != problems.FakeStub ||
		in.Fakes[1].Name != "fixed" || in.Fakes[1].Kind != problems.FakeOther || !strings.Contains(in.Fakes[0].Patch, "+return 0") ||
		len(in.Flags) != 1 || in.Flags[0].Fix != "Check Square(-3) and Square(0) too." || in.Risk == nil || in.Risk.Why != "Only arithmetic." ||
		in.Note != "Tried two ways." {
		t.Fatalf("call %+v", c)
	}

	// -file gives the attack as JSON, and flags add to it; -json prints
	// the record as spec-check -attack reads it.
	file := w.file("attack.json", `{"fakes":[{"name":"hard","kind":"hard-coded","patch":"diff --git a/x b/x\n"}],"risk":{"level":"high","why":"It decides who pays."}}`)
	var rec problems.AttackRecord
	if err := json.Unmarshal([]byte(w.must("attack", "-problem", "pilot", "-spec", "s-t2", "-file", file, "-fake", "stub:stub="+stub, "-json")), &rec); err != nil {
		t.Fatal(err)
	}
	if a, err := rec.Open(); err != nil || len(a.Fakes) != 2 || a.Fakes[0].Name != "hard" || a.Risk.Level != problems.RiskHigh {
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

func (w *deskWorld) callCount() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.calls)
}
