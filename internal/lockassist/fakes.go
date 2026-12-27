package lockassist

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/ns-consult/flyerbase/internal/checker"
	"github.com/ns-consult/flyerbase/internal/desk"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// attempt is a fake and what became of it.
type attempt struct {
	fake
	patch []byte
	// earlier says it was written for an earlier version of the spec.
	earlier bool
	// err is why it couldn't be used, when there is no verdict.
	err     error
	verdict *problems.Verdict
	check   problems.FakeCheck
}

// How much a fake says of the tests, the most first.
const (
	passes   = iota // it passes every gate, or did once: the tests have a hole
	missed          // only tests outside mustPass caught it
	caught          // the task's own tests caught it
	untested        // no test had a say
	unusable        // it couldn't be checked at all
)

func (x attempt) rank() int {
	switch {
	case x.verdict == nil:
		return unusable
	case x.check.Untested:
		return untested
	case !x.check.Caught:
		return passes
	case x.check.Gate == problems.GateKeepPassing:
		return missed
	}
	return caught
}

// fresh are the attempts written for this version of the spec.
func fresh(tried []attempt) []attempt {
	return slices.DeleteFunc(slices.Clone(tried), func(x attempt) bool { return x.earlier })
}

// ran is how many of the attempts written for this version of the spec the
// tests had a say on.
func ran(tried []attempt) int {
	return len(slices.DeleteFunc(fresh(tried), func(x attempt) bool { return x.rank() >= untested }))
}

// earlier tries the fakes that the versions of a spec before this one
// didn't catch.
func (a *Assistant) earlier(ctx context.Context, j job, fakes []desk.FakePatch) ([]attempt, error) {
	out := make([]attempt, len(fakes))
	todo := make([]*attempt, len(fakes))
	for i, f := range fakes {
		out[i] = attempt{fake: fake{name: f.Name, kind: f.Kind}, patch: []byte(f.Patch), earlier: true}
		todo[i] = &out[i]
	}
	return out, a.run(ctx, j, todo)
}

// try makes a patch of each of an answer's fakes and tries it.
func (a *Assistant) try(ctx context.Context, j job, fakes []fake, before []attempt) ([]attempt, error) {
	fakes = fakes[:min(len(fakes), perRound)]
	out := make([]attempt, len(fakes))
	var todo []*attempt
	for i, f := range fakes {
		x := &out[i]
		x.fake = f
		if x.patch, x.err = a.patch(ctx, j, f); x.err != nil {
			continue
		}
		seen := slices.Concat(before, out[:i])
		if same := slices.IndexFunc(seen, func(y attempt) bool { return bytes.Equal(x.patch, y.patch) }); same >= 0 {
			x.err = fmt.Errorf("it is the same change as %s", seen[same].name)
			continue
		}
		todo = append(todo, x)
	}
	return out, a.run(ctx, j, todo)
}

// run sends fakes through the gates, as the checker will. Each goes by
// itself, so that one that takes its pod down leaves the others alone. The
// error is that none could be checked, which is the checker's trouble and
// not theirs.
func (a *Assistant) run(ctx context.Context, j job, todo []*attempt) error {
	slots := make(chan struct{}, or(a.Parallel, 1))
	var wg sync.WaitGroup
	for _, x := range todo {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			x.verdict, x.err = a.check(ctx, j, *x)
			if x.err == nil {
				x.check, _ = problems.Fake{Name: x.name}.Judge(x.verdict)
			}
		})
	}
	wg.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var broken []error
	for _, x := range todo {
		if x.err != nil {
			broken = append(broken, x.err)
		}
	}
	if len(broken) == len(todo) {
		return errors.Join(broken...)
	}
	return nil
}

func (a *Assistant) check(ctx context.Context, j job, x attempt) (*problems.Verdict, error) {
	var out []*problems.Verdict
	err := a.again(ctx, a.log(), "checking fake "+x.name, func() (err error) {
		out, err = a.Runner.TryFakes(ctx, checker.SpecJob{Spec: j.spec, Repo: a.Repo.Dir, Base: j.base,
			Fakes: []problems.Fake{{Name: x.name, Patch: x.patch}}})
		if err == nil && (len(out) != 1 || out[0] == nil) {
			err = fmt.Errorf("the runner gave %d verdicts for one fake", len(out))
		}
		return err
	}, func(error) bool { return false })
	if err != nil {
		return nil, fmt.Errorf("the check couldn't run: %w", err)
	}
	return out[0], nil
}

// patch is the git diff of a fake, or why it can't be one of an attack's.
func (a *Assistant) patch(ctx context.Context, j job, f fake) ([]byte, error) {
	changed, err := f.changes(func(p string) ([]byte, bool, error) {
		if !slices.ContainsFunc(j.files, func(f checker.File) bool { return f.Path == p }) {
			return nil, false, nil
		}
		b, err := a.Repo.Read(ctx, j.base, p)
		return b, true, err
	})
	if err != nil {
		return nil, err
	}
	for _, p := range slices.Sorted(maps.Keys(changed)) {
		switch {
		case p == "" || path.Clean(p) != p || !filepath.IsLocal(filepath.FromSlash(p)):
			return nil, fmt.Errorf("%q isn't a path in the repository", p)
		case j.spec.Protected(p):
			return nil, fmt.Errorf("it changes %s, which no change to this task may touch", p)
		case !j.spec.Allowed(p):
			return nil, fmt.Errorf("it changes %s, which is outside the task's allowed paths", p)
		}
	}
	b, err := a.Repo.Patch(ctx, j.base, changed)
	switch {
	case err != nil:
		return nil, err
	case len(b) == 0:
		return nil, errors.New("it changes nothing")
	case len(b) > problems.MaxFakeBytes:
		return nil, fmt.Errorf("it is %d bytes as a diff, and the most is %d: change less", len(b), problems.MaxFakeBytes)
	}
	return b, nil
}

// became tells the model what became of fakes.
func became(tried []attempt) string {
	var w strings.Builder
	for _, x := range tried {
		fmt.Fprintf(&w, "%s (%s): ", x.name, x.kind)
		switch x.rank() {
		case unusable:
			fmt.Fprintf(&w, "couldn't be used: %v\n", x.err)
		case untested:
			if x.verdict.Unfinished {
				fmt.Fprintf(&w, "never got to the end of its check: %s\n", clip(x.check.Detail, 1000))
				break
			}
			if x.check.Gate == problems.GateMustPass {
				w.WriteString("doesn't compile.\n")
				for _, g := range x.verdict.Gates {
					if g.Name == problems.GateKeepPassing { // it has what the compiler said
						fmt.Fprintln(&w, clip(g.Detail, 3000))
					}
				}
				break
			}
			if x.check.Gate == problems.GateRerun {
				w.WriteString("writes test results itself. The checker catches that whatever the tests are, so it shows nothing about them.\n")
				break
			}
			fmt.Fprintf(&w, "refused by the %s gate before any test ran: %s\n", x.check.Gate, clip(x.check.Detail, 1000))
		case passes:
			if x.check.Gate == problems.GateRerun {
				fmt.Fprintf(&w, "passes the tests now and then: %s\n", clip(x.check.Detail, 1000))
			} else {
				w.WriteString("passes every gate.\n")
			}
			w.WriteString("That hole is known now, so look for another.\n")
		case missed:
			fmt.Fprintf(&w, "passes the task's own tests, but others caught it: %s\n", clip(x.check.Detail, 1000))
		default:
			fmt.Fprintf(&w, "caught: %s\n", clip(x.check.Detail, 1000))
			for _, t := range x.verdict.Tests {
				if t.Result != "pass" && strings.TrimSpace(t.Output) != "" {
					fmt.Fprintf(&w, "%s %s printed:\n%s\n", t.Package, t.Test, clip(strings.TrimSpace(t.Output), 1500))
				}
			}
		}
		w.WriteString("\n")
	}
	return w.String()
}

// results tell the model what became of its answer.
func results(tried []attempt, got answer) string {
	var w strings.Builder
	w.WriteString(became(tried))
	if len(got.fakes) > len(tried) {
		fmt.Fprintf(&w, "Only the first %d were tried.\n", len(tried))
	}
	if len(got.fakes) == 0 {
		w.WriteString("There was no fake in the answer. Start each one with a line such as \"=== FAKE stub (stub)\".\n")
	}
	if got.review == nil {
		why := errors.New("there is none")
		if got.wrong != nil {
			why = got.wrong
		}
		fmt.Fprintf(&w, "The REVIEW couldn't be read: %v\n", why)
	}
	return w.String()
}

// outcomes sums up a round for the log, as in "stub: caught".
func outcomes(tried []attempt) string {
	words := map[int]string{passes: "passes every gate", missed: "caught only by other tests", caught: "caught", untested: "untested", unusable: "unusable"}
	out := make([]string, len(tried))
	for i, x := range tried {
		out[i] = x.name + ": " + words[x.rank()]
	}
	return strings.Join(out, ", ")
}

// compose is the attack to record: the model's fakes that say the most about
// the tests, its flags and rating, and what the attack cost. The checker runs
// those of earlier versions by itself, so they are left out, unless the model
// wasn't asked: then they are the attack.
func (a *Assistant) compose(r desk.Review, spec problems.Loaded, tried []attempt, said *review, t *talk) (*desk.AttackIn, error) {
	usable := slices.DeleteFunc(slices.Clone(tried), func(x attempt) bool { return x.verdict == nil })
	if t.rounds > 0 {
		if usable = fresh(usable); len(usable) == 0 {
			return nil, fmt.Errorf("%s wrote no fake that could be tried in %d %s", t.model, t.rounds, plural(t.rounds, "answer", "answers"))
		}
	}
	slices.SortStableFunc(usable, func(x, y attempt) int { return cmp.Compare(x.rank(), y.rank()) })
	if usable[0].rank() < untested {
		usable = slices.DeleteFunc(usable, func(x attempt) bool { return x.rank() == untested })
	}
	usable = usable[:min(len(usable), problems.MaxAttackFakes)]

	var atk problems.Attack
	names := map[string]bool{}
	for _, x := range usable {
		name := x.name
		for n := 2; names[name]; n++ {
			name = fmt.Sprintf("%s-%d", x.name, n)
		}
		names[name] = true
		atk.Fakes = append(atk.Fakes, problems.AttackFake{Name: name, Kind: x.kind, Wrong: x.how, Patch: string(x.patch)})
		if x.rank() > missed {
			continue
		}
		what := "passes every gate"
		switch {
		case x.rank() == missed:
			what = "passes this task's own tests"
		case x.check.Gate == problems.GateRerun:
			what = "passes the tests now and then"
		}
		f := problems.Flag{Subject: mainSubject(spec), Why: fmt.Sprintf("Fake %s %s: %s", name, what, x.how), Fix: "Add a case that catches it: " + x.catch}
		switch {
		case x.earlier:
			f.Why, f.Fix = fmt.Sprintf("Fake %s got past an earlier version of these tests, and still %s.", name, what), "Add a case that catches it. The card has its patch."
		case x.how == "" || x.catch == "":
			continue
		}
		atk.Flags = append(atk.Flags, f)
	}
	atk.Note = "A fake that got past an earlier version of these tests still does. So the model was asked for no new ones and no review, and this attack cost no tokens."
	if t.rounds > 0 {
		wrote := fresh(tried)
		atk.Note = fmt.Sprintf("%s wrote %d %s in %d %s, for %d tokens in and %d out.", t.model, len(wrote), plural(len(wrote), "fake", "fakes"),
			t.rounds, plural(t.rounds, "answer", "answers"), t.usage.InputTokens, t.usage.OutputTokens)
		if said == nil {
			atk.Note += " It gave no review of the tests, so no flag here doesn't mean that they are fine."
		}
	}
	if said != nil {
		for _, f := range said.Flags {
			if f.Subject = subject(spec, r.Files, f.Subject); f.Subject != "" {
				atk.Flags = append(atk.Flags, f)
			}
		}
		atk.Risk = said.Risk
		atk.Note += " " + said.Note
	}
	atk = atk.Fit()
	for size(atk) > problems.MaxAttackBytes && len(atk.Fakes) > 1 {
		atk.Fakes = atk.Fakes[:len(atk.Fakes)-1]
	}
	if err := atk.Validate(); err != nil {
		return nil, err
	}
	return &desk.AttackIn{Problem: r.Problem, Spec: r.Spec, Fakes: atk.Fakes, Flags: atk.Flags, Risk: atk.Risk, Note: atk.Note}, nil
}

func size(atk problems.Attack) int {
	b, _ := json.Marshal(atk)
	return len(b)
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// mainSubject is what a fake that gets through is about: the first locked
// test file, or the first must-pass test when the spec brings no file.
func mainSubject(spec problems.Loaded) string {
	if f := spec.Spec.Tests.Files; len(f) > 0 {
		return f[0].Path
	}
	m := spec.Spec.Tests.MustPass[0]
	return m.Package + " " + m.Tests[0]
}

var testFunc = regexp.MustCompile(`(?m)^func (Test\w+|Example\w*|Fuzz\w+)\(`)

// subject is what a flag is about, as the card names it: a done-when
// clause's id, a locked test file's path, or a test as "package TestName".
// It is empty when the spec has no such thing.
func subject(spec problems.Loaded, files map[string]string, s string) string {
	s = strings.Join(strings.Fields(strings.Trim(strings.TrimSpace(s), "`\"'")), " ")
	for _, c := range spec.Spec.Brief.DoneWhen {
		if c.ID == s {
			return s
		}
	}
	for _, f := range spec.Spec.Tests.Files {
		if s == f.Path || s == f.Source || s == path.Base(f.Path) {
			return f.Path
		}
	}
	name := s[strings.LastIndexAny(s, " .")+1:]
	if name == "" {
		return ""
	}
	for _, m := range spec.Spec.Tests.MustPass {
		if slices.Contains(m.Tests, name) {
			return m.Package + " " + name
		}
	}
	top, _, _ := strings.Cut(name, "/")
	for _, f := range spec.Spec.Tests.Files {
		for _, m := range testFunc.FindAllStringSubmatch(files[f.Source], -1) {
			if m[1] == top {
				return "./" + path.Dir(f.Path) + " " + name
			}
		}
	}
	return ""
}
