package lockassist

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/checker"
	"github.com/ns-consult/flyerbase/internal/desk"
	"github.com/ns-consult/flyerbase/internal/modelgw"
	"github.com/ns-consult/flyerbase/internal/problems"
)

func loadSpec(t *testing.T, body string) problems.Loaded {
	t.Helper()
	spec, err := checker.LoadSpec(t.TempDir()+"/spec", body, map[string]string{"tests/double_test.go": lockedTest})
	if err != nil {
		t.Fatal(err)
	}
	return spec
}

// A flag is about something the card can name, however the model wrote it.
func TestSubject(t *testing.T) {
	t.Parallel()
	spec, files := loadSpec(t, specBody("t1")), map[string]string{"tests/double_test.go": lockedTest}
	for in, want := range map[string]string{
		"twice":                                "twice",
		" `twice` ":                            "twice",
		"calc/double_test.go":                  "calc/double_test.go",
		"tests/double_test.go":                 "calc/double_test.go",
		"double_test.go":                       "calc/double_test.go",
		"TestDouble":                           "./calc TestDouble",
		"./calc  TestDouble":                   "./calc TestDouble",
		"calc.TestDouble":                      "./calc TestDouble",
		"TestZero":                             "./calc TestZero", // locked, and not a must-pass test
		"./calc TestZero/a_case":               "./calc TestZero/a_case",
		"TestHalf":                             "", // the repository's own
		"TestDouble (calc)":                    "",
		"The tests as a whole look fine to me": "",
		"calc.":                                "",
		"":                                     "",
	} {
		if got := subject(spec, files, in); got != want {
			t.Errorf("subject(%q) = %q, want %q", in, got, want)
		}
	}

	// What a hole is about, for a spec with files and one without.
	if got := mainSubject(spec); got != "calc/double_test.go" {
		t.Errorf("the main subject is %q", got)
	}
	spec.Spec.Tests.Files = nil
	if got := mainSubject(spec); got != "./calc TestDouble" {
		t.Errorf("with no locked files, the main subject is %q", got)
	}
}

// An attack fits what the desk takes: the fakes that say the most, as many
// as it may have.
func TestCompose(t *testing.T) {
	t.Parallel()
	spec := loadSpec(t, specBody("t1"))
	r := desk.Review{Problem: "p1", Task: "t1", Spec: "s"}
	talk := &talk{rounds: 2, model: "gemini-3.8-flash", usage: modelgw.Usage{InputTokens: 7, OutputTokens: 5}}
	attempts := func(n, bytes int) []attempt {
		var out []attempt
		for i := range n {
			x := attempt{fake: fake{name: fmt.Sprintf("f%d", i), kind: "stub", how: "how", catch: "catch"}, patch: []byte(strings.Repeat("x", bytes)),
				verdict: &problems.Verdict{}, check: problems.FakeCheck{Caught: true, Gate: problems.GateMustPass}}
			if i == n-1 {
				x.verdict, x.check = &problems.Verdict{Passed: true}, problems.FakeCheck{} // the last is the one with something to say
			}
			out = append(out, x)
		}
		return out
	}
	for _, c := range []struct {
		n, bytes int
		want     []string
	}{
		{1, 10, []string{"f0"}},
		{6, 10, []string{"f5", "f0", "f1", "f2", "f3", "f4"}},
		{8, 10, []string{"f7", "f0", "f1", "f2", "f3", "f4"}},
		{6, 60 << 10, []string{"f5", "f0", "f1", "f2"}}, // 256 KiB in all
	} {
		in, err := (&Assistant{}).compose(r, spec, attempts(c.n, c.bytes), nil, talk)
		if err != nil {
			t.Errorf("%d fakes of %d bytes: %v", c.n, c.bytes, err)
			continue
		}
		var names []string
		for _, f := range in.Fakes {
			names = append(names, f.Name)
			if f.Wrong != "how" {
				t.Errorf("%s is said to be wrong in this: %q", f.Name, f.Wrong)
			}
		}
		if !slices.Equal(names, c.want) || len(in.Flags) != 1 || !strings.HasPrefix(in.Flags[0].Why, "Fake "+c.want[0]+" passes every gate") {
			t.Errorf("%d fakes of %d bytes: %v with flags %+v, want %v", c.n, c.bytes, names, in.Flags, c.want)
		}
	}

	// Those of earlier versions are the checker's to run.
	tried := attempts(8, 10)
	for i := range 3 {
		tried[i].earlier = true
	}
	if in, err := (&Assistant{}).compose(r, spec, tried, nil, talk); err != nil || len(in.Fakes) != 5 || in.Fakes[0].Name != "f7" || in.Fakes[1].Name != "f3" ||
		!strings.HasPrefix(in.Note, "gemini-3.8-flash wrote 5 fakes in 2 answers, ") {
		t.Errorf("with earlier fakes: %+v, %v", in, err)
	}

	// A model that says too much is cut short, not refused.
	long := &review{Note: strings.Repeat("n", 2000), Risk: &problems.AttackRisk{Level: "high", Why: strings.Repeat("w", 2000)},
		Flags: slices.Repeat([]problems.Flag{{Subject: "TestDouble", Why: strings.Repeat("w", 2000), Fix: "f\nf"}}, 30)}
	in, err := (&Assistant{}).compose(r, spec, attempts(1, 10), long, talk)
	if err != nil || len(in.Flags) != problems.MaxFlags || in.Risk.Level != "high" || in.Flags[1].Fix != "f f" ||
		!strings.HasPrefix(in.Note, "gemini-3.8-flash wrote 1 fake in 2 answers, for 7 tokens in and 5 out. nnn") {
		t.Errorf("a long review: %+v, %v", in, err)
	}

	// A fake that gets through and doesn't say how gets no flag, since a flag
	// has to say why.
	mute := attempts(1, 10)
	mute[0].how = ""
	if in, err := (&Assistant{}).compose(r, spec, mute, &review{}, talk); err != nil || in.Flags != nil || in.Risk != nil {
		t.Errorf("a fake that doesn't say how: %+v, %v", in, err)
	}
	mute = attempts(1, 10)
	mute[0].catch = ""
	if in, err := (&Assistant{}).compose(r, spec, mute, &review{}, talk); err != nil || in.Flags != nil {
		t.Errorf("a fake that doesn't say what catches it: %+v, %v", in, err)
	}
}

// A fake that writes test results itself says nothing about the tests, nor does one that
// ended the machine they ran on, and the model is told so. One that the tests caught
// only when they ran again has shown a hole.
func TestFakesTheSecondRunCatches(t *testing.T) {
	judged := func(name, result string) attempt {
		v := &problems.Verdict{Gates: []problems.Gate{{Name: problems.GateMustPass, Passed: true}, {Name: problems.GateRerun, Detail: "why"}},
			Rerun: []problems.TestResult{{Package: "./calc", Test: "TestDouble", Result: result}}}
		fc, _ := problems.Fake{Name: name}.Judge(v)
		return attempt{fake: fake{name: name, kind: problems.FakeOther, how: "h", catch: "c"}, patch: []byte(name), verdict: v, check: fc}
	}
	forger, lucky := judged("forger", "forged"), judged("lucky", "fail")
	if forger.rank() != untested || lucky.rank() != passes {
		t.Errorf("ranks %d and %d", forger.rank(), lucky.rank())
	}
	if got := became([]attempt{forger}); got != "forger (other): writes test results itself. The checker catches that whatever the tests are, so it shows nothing about them.\n\n" {
		t.Errorf("the model is told %q", got)
	}
	hungry := judged("hungry", "fail")
	hungry.verdict = &problems.Verdict{Gates: []problems.Gate{{Name: problems.GateMustPass, Detail: "it ended its machine"}}, Unfinished: true}
	hungry.check, _ = problems.Fake{Name: "hungry"}.Judge(hungry.verdict)
	if got := became([]attempt{hungry}); hungry.rank() != untested || got != "hungry (other): never got to the end of its check: it ended its machine\n\n" {
		t.Errorf("the model is told %q", got)
	}
	r := desk.Review{Problem: "p1", Task: "t1", Spec: "s"}
	in, err := (&Assistant{}).compose(r, loadSpec(t, specBody("t1")), []attempt{forger, lucky}, &review{}, &talk{rounds: 1, model: "m"})
	if err != nil || len(in.Flags) != 1 || !strings.HasPrefix(in.Flags[0].Why, "Fake lucky passes the tests now and then: ") {
		t.Errorf("%+v, %v", in, err)
	}
}
