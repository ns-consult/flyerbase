package problems

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// commits writes files into the fixture's repository, or takes those away that hold
// nothing, commits that and returns the commit.
func (f *fixture) commits(files map[string]string) string {
	f.t.Helper()
	for rel, body := range files {
		if body == "" {
			if err := os.Remove(filepath.Join(f.repo, rel)); err != nil {
				f.t.Fatal(err)
			}
			continue
		}
		writeFiles(f.t, f.repo, map[string]string{rel: body})
	}
	git(f.t, f.repo, "add", "-A")
	git(f.t, f.repo, "commit", "-q", "--allow-empty", "-m", "moved on")
	return git(f.t, f.repo, "rev-parse", "HEAD")
}

// A fake is tried on the base, or on the newest commit before it that its patch applies to.
func TestFakeBase(t *testing.T) {
	t.Parallel()
	const other = "package calc\n\n// Add adds.\nfunc Add(a, b int) int { return b - a }\n\n// Sub returns a minus b.\nfunc Sub(a, b int) int { return a - b }\n"
	f := newFixture(t, mappedTask(), nil)
	stub := f.patch(edits(map[string]string{"calc/calc.go": stubAdd}))
	brings := f.patch(edits(map[string]string{"calc/more.go": "package calc\n", "report/new.go": "package report\n"}))
	first := git(t, f.repo, "rev-parse", "HEAD")
	was, err := os.ReadFile(filepath.Join(f.repo, "calc/calc.go"))
	if err != nil {
		t.Fatal(err)
	}
	f.commits(map[string]string{"calc/calc.go": "package calc\n\n// For a while.\n"})
	near := f.commits(map[string]string{"calc/calc.go": string(was), "README.md": "# fixture, moved on\n"}) // stub fits again
	onSide := f.patch(edits(map[string]string{"report/report.go": reportGo + "\n// More.\n"}))

	// Another branch has something else in calc.go for a while. The main one, which it goes
	// into, never had that.
	git(t, f.repo, "checkout", "-q", "-b", "side")
	f.commits(map[string]string{"calc/calc.go": "package calc\n\n// Only on the side.\n"})
	sides := f.patch(edits(map[string]string{"calc/calc.go": "package calc\n\n// Only there.\n"}))
	f.commits(map[string]string{"calc/calc.go": "package calc\n\n// What goes into the main one.\n"})
	git(t, f.repo, "checkout", "-q", "main")
	f.commits(map[string]string{"calc/more.go": "package calc\n\n// More.\n"})
	git(t, f.repo, "merge", "-q", "-s", "ours", "--no-commit", "side")
	moved := f.commits(map[string]string{"calc/calc.go": other})
	fits := f.patch(edits(map[string]string{"calc/calc.go": strings.Replace(other, "b - a", "0", 1)}))
	head := f.commits(map[string]string{"README.md": "# fixture, once more\n"})
	bare := filepath.Join(t.TempDir(), "mirror")
	git(t, f.repo, "clone", "-q", "--bare", f.repo, bare)

	for name, c := range map[string]struct {
		base  string
		patch []byte
		want  string
	}{
		"one that fits":                             {head, fits, head},
		"one whose file has changed since":          {head, stub, git(t, f.repo, "rev-parse", moved+"^")},
		"the same one, from before that":            {near, stub, near},
		"from the first commit":                     {first, stub, first},
		"one that fits the first commit's files":    {head, brings, near},
		"one that changes what nobody touched":      {head, onSide, head},
		"one for a branch that only went into this": {head, sides, head},
		"one for a file that never was there":       {head, []byte(strings.ReplaceAll(string(stub), "calc.go", "none.go")), head},
		"one that is no patch":                      {head, []byte("not a patch\n"), head},
		"nothing":                                   {head, nil, head},
	} {
		// In a subdirectory git would leave out what is outside of it, and a mirror has no
		// files.
		for _, repo := range []string{f.repo, filepath.Join(f.repo, "report"), bare} {
			got, err := Checker{TempDir: t.TempDir()}.FakeBase(context.Background(), repo, c.base, c.patch)
			if err != nil || got != c.want {
				t.Errorf("%s, in %s: %.12s, %v; want %.12s", name, filepath.Base(repo), got, err, c.want)
			}
		}
	}
	if s := git(t, f.repo, "status", "--porcelain"); s != "" {
		t.Errorf("the checkout has changed: %s", s)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if got, err := (Checker{TempDir: t.TempDir()}).FakeBase(ctx, f.repo, head, stub); err == nil {
		t.Errorf("after the end: %q, and no error", got)
	}
}

// It looks back over so many versions of the fake's files, however many others changed.
func TestFakeBaseLooksBack(t *testing.T) {
	t.Parallel()
	f := newFixture(t, mappedTask(), nil)
	stub := f.patch(edits(map[string]string{"calc/calc.go": stubAdd}))
	want := git(t, f.repo, "rev-parse", "HEAD")
	c := Checker{TempDir: t.TempDir()}
	head := ""
	for n := range fakeLooksBack {
		f.commits(map[string]string{"calc/calc.go": fmt.Sprintf("package calc\n\n// Version %d.\n", n)})
		head = f.commits(map[string]string{"README.md": fmt.Sprintf("# fixture %d\n", n)})
	}
	if got, err := c.FakeBase(context.Background(), f.repo, head, stub); err != nil || got != want {
		t.Errorf("after %d versions: %.12s, %v; want %.12s", fakeLooksBack, got, err, want)
	}
	head = f.commits(map[string]string{"calc/calc.go": "package calc\n\n// One more.\n"})
	if got, err := c.FakeBase(context.Background(), f.repo, head, stub); err != nil || got != head {
		t.Errorf("after one more: %.12s, %v; want %.12s", got, err, head)
	}
}

// Where the base has moved on, a spec check tries a fake on the commit that it was written
// for, and the card says so. The tests judge it as they would have there. The base itself is
// the newest one all the same.
func TestSpecCheckFakeFromBefore(t *testing.T) {
	t.Parallel()
	f := newFixture(t, mappedTask(), nil)
	patch := func(body string) []byte { return f.patch(edits(map[string]string{"calc/calc.go": body})) }
	fakes := []Fake{{Name: "stub", Patch: patch(stubAdd)}, {Name: "hard-coded", Patch: patch(hardcodedAdd)}, {Name: "broken", Patch: patch("package calc\n\nfunc Add(")}}
	before := git(t, f.repo, "rev-parse", "HEAD")
	was := f.specCheck(SpecInput{Runs: 1, Fakes: fakes})
	head := f.commits(map[string]string{"calc/calc.go": "package calc\n\n// Add adds.\nfunc Add(a, b int) int { return b - a }\n\n// Sub returns a minus b.\nfunc Sub(a, b int) int { return a - b }\n"})
	fakes = append(fakes, Fake{Name: "now", Patch: patch(strings.Replace(stubAdd, "return 0", "return a", 1))},
		Fake{Name: "never", Patch: []byte(strings.ReplaceAll(string(fakes[0].Patch), "calc.go", "none.go"))})
	card := f.specCheck(SpecInput{Runs: 1, Fakes: fakes})
	if card.Base != head || card.Lockable || len(card.Fakes) != 5 {
		t.Fatalf("on %.12s: %+v", head, card)
	}
	for i, fc := range card.Fakes {
		on := ""
		if i < 3 {
			on = before
			want := was.Fakes[i]
			want.Base = on
			fc.Detail, want.Detail = "", ""
			if fc != want {
				t.Errorf("%s: %+v, want %+v", fc.Name, fc, want)
			}
		}
		if fc.Base != on {
			t.Errorf("%s was tried on %q, want %q", fc.Name, fc.Base, on)
		}
	}
	if f := card.Fakes[3]; !f.Caught || f.Gate != GateMustPass {
		t.Errorf("the one for the base: %+v", f)
	}
	if f := card.Fakes[4]; f.Caught || !f.Untested || f.Gate != GateApply {
		t.Errorf("the one that fits nowhere: %+v", f)
	}
	if got, want := kinds(card), []string{"fake-passes! hard-coded", "fake-untested broken", "fake-untested never"}; !slices.Equal(got, want) {
		t.Fatalf("findings %v, want %v", got, want)
	}
	tried := fmt.Sprintf(" It was tried on %.12s, the newest commit that its patch still applies to.", before)
	if d := card.Findings; !strings.HasSuffix(d[0].Detail, "so the tests can be gamed this way."+tried) || !strings.HasSuffix(d[1].Detail, tried) || strings.Contains(d[2].Detail, "It was tried on") {
		t.Errorf("findings %+v", d)
	}
	s := card.Summary()
	on := fmt.Sprintf(", on %.12s, since it no longer applies to the base\n", before)
	for _, want := range []string{"stub: caught by must-pass" + on, "hard-coded: PASSED every gate" + on, "broken: untested, it doesn't build" + on, "now: caught by must-pass\n", "never: untested, refused by apply\n"} {
		if !strings.Contains(s, want) {
			t.Errorf("the summary doesn't say %q:\n%s", want, s)
		}
	}
}

// A verdict on another commit than the one that a fake has to be tried on isn't taken.
func TestFinishCardWantsTheFakesBase(t *testing.T) {
	t.Parallel()
	f := newFixture(t, mappedTask(), nil)
	stub := Fake{Name: "stub", Patch: f.patch(edits(map[string]string{"calc/calc.go": stubAdd}))}
	first := git(t, f.repo, "rev-parse", "HEAD")
	second := f.commits(map[string]string{"README.md": "# fixture, moved on\n"})
	head := f.commits(map[string]string{"calc/calc.go": "package calc\n"})
	ctx, c := context.Background(), Checker{TempDir: t.TempDir()}
	for _, x := range []struct {
		base, on string
		ok       bool
	}{{second, second, true}, {second, first, false}, {head, second, true}, {head, first, false}, {head, head, true}} {
		in := SpecInput{Spec: f.spec, Repo: f.repo, Base: x.base, Runs: 1, Fakes: []Fake{stub}}
		base, _, err := c.SpecBase(ctx, in)
		if err != nil {
			t.Fatal(err)
		}
		v, err := c.Check(ctx, Input{Spec: f.spec, Repo: f.repo, Base: x.on, Patch: stub.Patch, Fake: true})
		if err != nil {
			t.Fatal(err)
		}
		card, err := c.FinishCard(ctx, in, base, []*Verdict{v})
		if x.ok != (err == nil) || err != nil && !strings.Contains(err.Error(), "fake stub's verdict is for spec") {
			t.Errorf("a verdict on %.12s for the base %.12s: %+v, %v", x.on, x.base, card, err)
		}
	}
}
