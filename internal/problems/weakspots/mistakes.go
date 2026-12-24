package weakspots

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ns-consult/flyerbase/internal/problems/weakspots/probe"
)

// Mistake is something that the code around a fix could leave out or get
// wrong with no test noticing. A wrong fix that does so gets past them.
type Mistake struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Func string `json:"func"`
	// What says what the code can do, as in "leave out n++".
	What string `json:"what"`
	// Calls is how many calls the function is away from one that the fix
	// changes, and Changed is set for a line that the fix changes itself.
	Calls   int  `json:"calls"`
	Changed bool `json:"changed,omitempty"`
}

// mistakes makes small mistakes in the code around the fix, one at a time,
// and reports those that no test notices, the nearest to the fix first.
func (w *workspace) mistakes(ctx context.Context, r *Report) error {
	code, err := w.changeable(ctx)
	if err != nil {
		return err
	}
	w.say("looking for the code around the fix")
	near, err := w.near(ctx, code)
	if err != nil {
		return err
	}
	w.say("building it with small mistakes in it")
	slips, overlay, err := w.slips(ctx, code, near)
	if err != nil || len(slips) == 0 {
		return err
	}
	b := &binaries{workspace: w, overlay: overlay, code: code, built: map[string]string{}, near: map[string]bool{}}
	for id := range near {
		b.near[path.Join(w.module, path.Dir(id.file))] = true
	}
	pkgs, pattern := agreed(w.spec)
	mine, err := b.suites(ctx, pkgs, pattern)
	if err != nil {
		return err
	}
	all, err := b.suites(ctx, everywhere(w.spec), "")
	if err != nil {
		return err
	}
	for _, s := range all {
		r.Skipped += s.skipped
	}
	r.Failing = b.failing
	w.say("leaving out one part of the fix at a time")
	if err := b.withoutParts(ctx, r, mine, all); err != nil {
		return err
	}
	slips = slices.DeleteFunc(slips, func(s *slip) bool {
		return !slices.ContainsFunc(mine, func(t *suite) bool { return t.asked[s.n] })
	})
	slices.SortStableFunc(slips, nearest)
	r.Tried += len(slips)
	w.say("trying " + plural(len(slips), "small mistake") + " with the agreed tests")
	slips = w.unnoticed(ctx, mine, slips)
	w.say(fmt.Sprintf("trying the %d that got past them with every other test", len(slips)))
	// Of a function that can do nothing at all, that says it all.
	gone := map[string]bool{}
	for _, whole := range []bool{true, false} {
		for _, s := range w.unnoticed(ctx, all, slices.DeleteFunc(slices.Clone(slips), func(s *slip) bool {
			return s.whole != whole || gone[s.Path+"\x00"+s.Func]
		})) {
			gone[s.Path+"\x00"+s.Func] = whole
			r.Mistakes = append(r.Mistakes, s.Mistake)
		}
	}
	slices.SortStableFunc(r.Mistakes, func(a, b Mistake) int { return a.Calls - b.Calls })
	return ctx.Err()
}

// nearest puts mistakes in order: the fewest calls away from the fix first,
// then function by function, with the lines that the fix changes on top.
func nearest(a, b *slip) int {
	changed := 0
	switch {
	case a.Changed && !b.Changed:
		changed = -1
	case b.Changed && !a.Changed:
		changed = 1
	}
	return cmp.Or(a.Calls-b.Calls, strings.Compare(a.Path, b.Path), strings.Compare(a.Func, b.Func), changed, a.Line-b.Line, a.n-b.n)
}

// binaries are test programs of the checkout with an overlay.
type binaries struct {
	*workspace
	overlay string
	built   map[string]string // by package
	// code is what a hand-in may change, and near the packages of the code
	// around the fix.
	code []*source
	near map[string]bool
	// failing are the tests and packages that fail without a mistake too.
	failing []string
}

// isNear reports whether a package is one of those, by its import path or as
// go list names one that is built for a test.
func (b *binaries) isNear(pkg string) bool {
	pkg, _, _ = strings.Cut(pkg, " ")
	return b.near[pkg]
}

// build builds the test program of a package.
func (b *binaries) build(ctx context.Context, pkg string) (string, error) {
	if b.built[pkg] == "" {
		bin := filepath.Join(filepath.Dir(b.overlay), "test"+strconv.Itoa(len(b.built))+".exe")
		if out, err := b.goRun(ctx, "test", "-c", "-vet=off", "-overlay", b.overlay, "-o", bin, pkg); err != nil {
			return "", fmt.Errorf("building the tests of %s: %w\n%s", pkg, err, last(out))
		}
		b.built[pkg] = bin
	}
	return b.built[pkg], nil
}

// suite is a package's tests, or some of them.
type suite struct {
	pkg, dir, bin string
	args          []string
	// asked are the mistakes that the tests come across, and limit is how
	// long they may take with one of them.
	asked map[int]bool
	limit time.Duration
	// skipped is how many tests skip here, as without a database.
	skipped int
}

// suites builds the test programs of those packages that use the code around
// the fix, and runs them once with no mistake on. run limits them to the
// tests that it matches.
func (b *binaries) suites(ctx context.Context, pkgs []string, run string) ([]*suite, error) {
	// With -test, a package's test program is listed too, with all that is
	// in it.
	out, err := b.goRun(ctx, append([]string{"list", "-test", "-f", `{{.ImportPath}}{{"\t"}}{{.Dir}}{{"\t"}}{{join .Deps "\t"}}`}, pkgs...)...)
	if err != nil {
		return nil, fmt.Errorf("go list: %w\n%s", err, last(out))
	}
	var all []*suite
	for line := range strings.Lines(out) {
		f := strings.Split(strings.TrimSpace(line), "\t")
		pkg, isTest := strings.CutSuffix(f[0], ".test")
		if !isTest || len(f) < 2 || !slices.ContainsFunc(f[2:], b.isNear) {
			continue
		}
		s := &suite{pkg: pkg, dir: f[1]}
		if s.bin, err = b.build(ctx, pkg); err != nil {
			return nil, err
		}
		if run != "" {
			s.args = []string{"-test.run", run}
		}
		ok, err := b.firstRun(ctx, s)
		if err != nil {
			return nil, err
		}
		if !ok {
			b.failing = append(b.failing, pkg)
			continue
		}
		all = append(all, s)
	}
	return all, nil
}

var (
	failedTest  = regexp.MustCompile(`(?m)^--- FAIL: (\S+)`)
	skippedTest = regexp.MustCompile(`(?m)^--- SKIP: \S+`)
)

// firstRun runs a suite without a mistake, and leaves out the tests that
// fail all the same. It notes which mistakes the others come across.
func (b *binaries) firstRun(ctx context.Context, s *suite) (bool, error) {
	var bad []string
	for range 3 {
		dir, err := os.MkdirTemp(b.dir, "asked-")
		if err != nil {
			return false, err
		}
		s.limit = b.spec.Timeout
		var out bytes.Buffer
		start := time.Now()
		err = b.try(ctx, s, &out, probe.DirEnv+"="+dir, probe.ModuleEnv+"="+b.module)
		if err == nil {
			s.limit, s.asked = min(10*time.Second+5*time.Since(start), b.spec.Timeout), map[int]bool{}
			s.skipped = len(skippedTest.FindAllString(out.String(), -1))
			return true, eachLine(dir, probe.AskedFiles, func(line string) {
				if n, err := strconv.Atoi(line); err == nil {
					s.asked[n] = true
				}
			})
		}
		found := failedTest.FindAllStringSubmatch(out.String(), -1)
		if ctx.Err() != nil || len(found) == 0 {
			break
		}
		for _, m := range found {
			bad, b.failing = append(bad, regexp.QuoteMeta(m[1])), append(b.failing, s.pkg+" "+m[1])
		}
		s.args = append(slices.DeleteFunc(s.args, func(a string) bool { return strings.HasPrefix(a, "-test.skip=") }),
			"-test.skip=^("+strings.Join(bad, "|")+")$")
	}
	return false, ctx.Err()
}

// try runs a suite once.
func (w *workspace) try(ctx context.Context, s *suite, out *bytes.Buffer, env ...string) error {
	ctx, cancel := context.WithTimeout(ctx, s.limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, s.bin, s.args...) //nolint:gosec // the test program it built
	cmd.Dir, cmd.Env, cmd.WaitDelay = s.dir, append(slices.Clone(w.env), env...), 10*time.Second
	if out != nil {
		cmd.Stdout, cmd.Stderr, cmd.Args = out, out, append(cmd.Args, "-test.v")
	} else {
		cmd.Args = append(cmd.Args, "-test.failfast")
	}
	inGroup(cmd)
	err := cmd.Run()
	killGroup(cmd)
	return err
}

// unnoticed are the mistakes that all these tests pass with, in their
// order.
func (w *workspace) unnoticed(ctx context.Context, in []*suite, slips []*slip) []*slip {
	noticed := make([]bool, len(slips))
	next := make(chan int)
	var wg sync.WaitGroup
	for range atOnce() {
		wg.Go(func() {
			for i := range next {
				noticed[i] = slices.ContainsFunc(in, func(s *suite) bool {
					return s.asked[slips[i].n] && w.try(ctx, s, nil, probe.MistakeEnv+"="+strconv.Itoa(slips[i].n)) != nil
				})
			}
		})
	}
	for i := range slips {
		next <- i
	}
	close(next)
	wg.Wait()
	var out []*slip
	for i, s := range slips {
		if !noticed[i] {
			out = append(out, s)
		}
	}
	return out
}
