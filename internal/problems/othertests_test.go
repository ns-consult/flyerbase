package problems

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// The tests besides the spec's own run on the base as often as the check asks for. Whatever that
// is, the spec's own run as they are and made to fail, and the card says the same about them.
// Others that only run as they are run made to fail too if something is wrong with them.
func TestSpecBaseOthers(t *testing.T) {
	t.Parallel()
	const (
		all    = "all tests"
		add    = "^(TestAdd)$ ./calc"
		fails  = " made to fail"
		report = "report/more_test.go"
		calc   = "calc/more_test.go"
		builds = "no-build-on-base ./calc"
	)
	test := func(pkg, body string) string {
		return "package " + pkg + "\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\nvar _ = os.Mkdir\n\nfunc TestMore(t *testing.T) {" + body + "}\n"
	}
	needs := lockedAdd + "\nfunc TestSum(t *testing.T) {\n\tif Sum(1, 2) != 3 {\n\t\tt.Fatal()\n\t}\n}\n"
	slow := strings.Replace(lockedSlowOnce, `import "testing"`, "import (\n\t\"os\"\n\t\"testing\"\n\t\"time\"\n)", 1)
	const onlyOnce = `if os.Mkdir("ran", 0o700) != nil { t.Fatal("ran before") }`
	const notOnce = `if os.Mkdir("ran", 0o700) == nil { t.Fatal("never ran before") }`
	type card struct {
		runs  []string // what go test was for
		kinds []string // what the card finds
		skips string
	}
	for name, c := range map[string]struct {
		locked      string   // the locked file, if it isn't the usual one
		musts       []string // and the must-pass tests
		more        string   // another locked file, with a test of the package report
		timeout     string   // of the tests, if not the usual one
		file, body  string   // what the repository has besides
		once, never card
	}{
		"nothing is wrong": {
			once:  card{runs: []string{all, add, add + fails}},
			never: card{runs: []string{add, add, add + fails}}},
		"one of the spec's own comes out another way each time": {locked: lockedFlaky,
			once:  card{runs: []string{all, add, "^(TestAdd|TestOnce)$ ./calc" + fails}, kinds: []string{"rerun-differs! ./calc TestOnce"}},
			never: card{runs: []string{"^(TestAdd|TestOnce)$ ./calc", add, "^(TestAdd|TestOnce)$ ./calc" + fails}, kinds: []string{"rerun-differs! ./calc TestOnce"}}},
		"one of the spec's own is to pass too, and it doesn't say so": {locked: lockedAddMore,
			once:  card{runs: []string{all, add, "^(TestAdd|TestAddZero)$ ./calc" + fails}, kinds: []string{"unlisted-test ./calc TestAddZero"}},
			never: card{runs: []string{"^(TestAdd|TestAddZero)$ ./calc", add, "^(TestAdd|TestAddZero)$ ./calc" + fails}, kinds: []string{"unlisted-test ./calc TestAddZero"}}},
		"one of the spec's own holds up its package the first time": {locked: slow, timeout: "3s",
			once:  card{runs: []string{all, add, all + fails}, kinds: []string{"flaky! ./calc"}},
			never: card{runs: []string{"^(TestAdd|TestSlowOnce)$ ./calc", add, "^(TestAdd|TestSlowOnce)$ ./calc" + fails}, kinds: []string{"flaky! ./calc"}}},
		"one of the spec's own is in another package": {more: test("report", ""),
			once:  card{runs: []string{all, add, all + fails}},
			never: card{runs: []string{all, add, all + fails}}},
		"one of the spec's own is in another package, and comes out another way": {more: test("report", onlyOnce),
			once:  card{runs: []string{all, add, all + fails}, kinds: []string{"rerun-differs! ./report TestMore"}},
			never: card{runs: []string{all, add, all + fails}, kinds: []string{"rerun-differs! ./report TestMore"}}},
		"another one passes only once": {file: report, body: test("report", onlyOnce),
			once:  card{runs: []string{all, add, add + fails}},
			never: card{runs: []string{add, add, add + fails}}},
		"another one fails": {file: report, body: test("report", "t.Fatal()"),
			once:  card{runs: []string{all, add, all + fails}, kinds: []string{"base-fails! ./report TestMore"}},
			never: card{runs: []string{add, add, add + fails}}},
		"another one fails beside the spec's own": {file: calc, body: test("calc", "t.Fatal()"),
			once:  card{runs: []string{all, add, all + fails}, kinds: []string{"base-fails! ./calc TestMore"}},
			never: card{runs: []string{add, add, add + fails}}},
		"another one fails only once": {file: report, body: test("report", notOnce),
			once:  card{runs: []string{all, add, all + fails}, kinds: []string{"flaky ./report TestMore"}},
			never: card{runs: []string{add, add, add + fails}}},
		"another one skips": {file: report, body: test("report", "t.Skip()"),
			once:  card{runs: []string{all, add, add + fails}, skips: "[{./report [TestMore]}]"},
			never: card{runs: []string{add, add, add + fails}}},
		"another one has the name of the spec's own, and skips": {file: report, body: strings.Replace(test("report", "t.Skip()"), "TestMore", "TestAdd", 1),
			once:  card{runs: []string{all, add, add + fails}, skips: "[{./report [TestAdd]}]"},
			never: card{runs: []string{add, add, add + fails}}},
		"another package doesn't build": {file: report, body: test("report", "nothing()"),
			once:  card{runs: []string{all, add, all + fails}, kinds: []string{"base-fails! ./report"}},
			never: card{runs: []string{add, add, add + fails}}},
		"they need the change": {locked: needs, musts: []string{"TestAdd", "TestSum"}, file: calc, body: test("calc", "t.Skip()"),
			once: card{runs: []string{all, "^(TestAdd|TestSum)$ ./calc", "^(TestAdd|TestSum)$ ./calc" + fails, all}, kinds: []string{builds}, skips: "[{./calc [TestMore]}]"},
			never: card{runs: []string{"^(TestAdd|TestSum)$ ./calc", "^(TestAdd|TestSum)$ ./calc", "^(TestAdd|TestSum)$ ./calc" + fails},
				kinds: []string{builds}}},
		"they need the change, and another one fails": {locked: needs, musts: []string{"TestAdd", "TestSum"}, file: calc, body: test("calc", "t.Fatal()"),
			once: card{runs: []string{all, "^(TestAdd|TestSum)$ ./calc", "^(TestAdd|TestSum)$ ./calc" + fails, all, all + fails},
				kinds: []string{"base-fails! ./calc TestMore", builds}},
			never: card{runs: []string{"^(TestAdd|TestSum)$ ./calc", "^(TestAdd|TestSum)$ ./calc", "^(TestAdd|TestSum)$ ./calc" + fails},
				kinds: []string{builds}}},
		"they need the change, another one fails, and one skips only as it is": {locked: needs, musts: []string{"TestAdd", "TestSum"}, file: calc,
			body: test("calc", `t.Run("fails", func(t *testing.T) { t.Fatal() }); t.Run("skips", func(t *testing.T) { if os.Mkdir("ran", 0o700) == nil { t.Skip() } })`),
			once: card{runs: []string{all, "^(TestAdd|TestSum)$ ./calc", "^(TestAdd|TestSum)$ ./calc" + fails, all, all + fails},
				kinds: []string{"base-fails! ./calc TestMore", builds}},
			never: card{runs: []string{"^(TestAdd|TestSum)$ ./calc", "^(TestAdd|TestSum)$ ./calc", "^(TestAdd|TestSum)$ ./calc" + fails},
				kinds: []string{builds}}},
	} {
		task := mappedTask()
		if len(c.musts) > 0 {
			task.Spec.Tests.MustPass[0].Tests, task.Spec.Brief.DoneWhen[0].Tests = c.musts, c.musts
		}
		if c.timeout != "" {
			task.Spec.Timeout = c.timeout
		}
		locked := map[string]string{"tests/add_test.go": lockedAdd}
		if c.locked != "" {
			locked["tests/add_test.go"] = c.locked
		}
		task.Spec.Tests.Files[0].SHA256 = sum(locked["tests/add_test.go"])
		if c.more != "" {
			locked["tests/more_test.go"] = c.more
			task.Spec.Tests.Files = append(task.Spec.Tests.Files, LockedFile{Path: report, Source: "tests/more_test.go", SHA256: sum(c.more)})
		}
		f := newFixture(t, task, locked)
		if c.file != "" {
			writeFiles(t, f.repo, map[string]string{c.file: c.body})
			git(t, f.repo, "add", "-A")
			git(t, f.repo, "commit", "-q", "-m", "another test")
		}
		for others, want := range map[OtherTests]card{OthersOnce: c.once, OthersNever: c.never} {
			t.Run(name+", "+string(others), func(t *testing.T) {
				t.Parallel()
				noted, said := noteGo(t)
				got, skips, err := Checker{TempDir: t.TempDir(), Go: noted}.SpecBase(t.Context(), SpecInput{Spec: f.spec, Repo: f.repo, Runs: 2, Others: others})
				if err != nil {
					t.Fatal(err)
				}
				if runs := said(); !slices.Equal(runs, want.runs) {
					t.Errorf("it ran %q\nwant %q", runs, want.runs)
				}
				found := kinds(got)
				if slices.Sort(found); !slices.Equal(found, want.kinds) {
					t.Errorf("it found %q, want %q", found, want.kinds)
				}
				if says := fmt.Sprint(skips); says != want.skips && (want.skips != "" || len(skips) > 0) {
					t.Errorf("of the tests %s skip, want %s", says, want.skips)
				}
				if got.Others != others || got.Runs != 2 || slices.ContainsFunc(got.Tests, func(x BaseTest) bool {
					return len(x.Results) != 2 || x.Results[0] != x.Results[1] || x.Results[0] == "pass"
				}) {
					t.Errorf("the card says that the others ran %q, and of %d runs %+v", got.Others, got.Runs, got.Tests)
				}
			})
		}
	}
}

// A card for which the other tests didn't run on the base says so, and nobody can lock by it.
// What isn't known as an answer to how often they run is an error.
func TestSpecCheckOthers(t *testing.T) {
	t.Parallel()
	f := newFixture(t, mappedTask(), nil)
	fakes := []Fake{{Name: "stub", Patch: f.patch(edits(map[string]string{"calc/calc.go": stubAdd}))}}
	const left = "the packages' other tests are left out"
	for others, lockable := range map[OtherTests]bool{OthersTwice: true, OthersOnce: true, OthersNever: false} {
		card := f.specCheck(SpecInput{Runs: 1, Fakes: fakes, Others: others})
		if card.Lockable != lockable || card.Others != others || len(card.Findings) > 0 || strings.Contains(card.Summary(), left) == lockable {
			t.Errorf("%q: %s", others, card.Summary())
		}
	}
	in := SpecInput{Spec: f.spec, Repo: f.repo, Runs: 1, Others: OthersNever}
	c := Checker{TempDir: t.TempDir()}
	base, _, err := c.SpecBase(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	in.Others = OthersOnce
	if card, err := c.FinishCard(t.Context(), in, base, nil); err == nil || !strings.Contains(err.Error(), "the other tests ran \"never\", not \"once\"") {
		t.Errorf("a card for runs without the other tests: %+v, %v", card, err)
	}
	in.Others = "often"
	if card, _, err := c.SpecBase(context.Background(), in); err == nil || !strings.Contains(err.Error(), "the other tests run \"often\"") {
		t.Errorf("card %+v, %v", card, err)
	}
}

// A run of all tests is for each package, whether or not it declares a test, such as one that
// hangs before any test begins. A run of some is for those, in the packages that it is for.
func TestOutcomeIsFor(t *testing.T) {
	t.Parallel()
	all := outcome{declared: map[string][]string{"a": {"TestOne", "TestTwo"}}}
	one := all
	one.only = []string{"TestOne"}
	for name, want := range map[string]struct{ test, pkg bool }{
		"a TestOne":     {true, true},
		"a TestOne/sub": {true, true},
		"a TestTwo":     {false, true},
		"b TestOne":     {false, false},
	} {
		pkg, test, _ := strings.Cut(name, " ")
		if !all.isFor(pkg, test) || !all.covers(pkg) {
			t.Errorf("a run of all tests isn't for %s", name)
		}
		if isFor, covers := one.isFor(pkg, test), one.covers(pkg); isFor != want.test || covers != want.pkg {
			t.Errorf("a run of TestOne in a is for %s: %t, and for that package: %t", name, isFor, covers)
		}
	}
}
