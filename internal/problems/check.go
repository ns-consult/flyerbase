package problems

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// buildAllowance is how long building the test binaries may take on top of
// the spec's timeout for running them.
const buildAllowance = 10 * time.Minute

// atOnce is how many of a package's tests that may run beside others (t.Parallel) do so. By
// itself go has as many as there are processors, and the pods of the platform's checker have
// two. But such tests mostly wait for something, so four of them take about half as long.
const atOnce = 4

// Checker checks hand-ins with the host's git, and with its go or node.
type Checker struct {
	// Git and Go are the binaries to run: "git" and "go" from PATH by
	// default.
	Git, Go string
	// TempDir holds the clean checkouts: os.TempDir() by default.
	TempDir string
	// Work, if set, is where a checkout goes while no other one is there,
	// instead of a new directory in TempDir. go's build cache goes by a package's
	// directory too, so there a check takes what was compiled at that path before.
	Work string
	// Env is added to the scrubbed environment the tests run in.
	Env []string
	// Now is the clock: time.Now by default.
	Now func() time.Time
	// Node is the node to run: "node" from PATH by default. NodeModules, if set, has the
	// packages that npm installed by some lock files: SHA256/node_modules, by the hash of each.
	// Those of a lock file that isn't there are taken from the repository's own checkout.
	Node, NodeModules string

	// node says that the tests run in Node (forSpec), and repo is the repository's checkout.
	node bool
	repo string
}

// Input is one hand-in to check against one task.
type Input struct {
	Spec Loaded
	// Repo is the git repository that holds the base commit and Head: "."
	// by default.
	Repo string
	// Base is the commit or ref to check against: the spec's base by
	// default, then HEAD.
	Base string
	// Patch is the hand-in as a git diff. When Head is set it is used
	// instead, and the hand-in is Head's change since its merge base with
	// Base.
	Patch []byte
	Head  string
	// PullRequest says that the hand-in is there to be merged, so it has to
	// bring the locked tests along: they then stay in the repository with the
	// change. Without it, as for a fake, the scope gate only remarks which
	// ones are left out.
	PullRequest bool
	// Runner is recorded in the verdict: local (the default), ci or
	// sandbox.
	Runner string
	// Protected are more globs no hand-in may change, on top of the spec's
	// own: in CI, the directory that holds every task spec.
	Protected []string
	// Holdout is the spec's pinned holdout, when the check has it. Its
	// hidden tests run in a fresh checkout once every other gate passed,
	// and only HoldoutReport says which ran and how.
	Holdout *LoadedHoldout
	// Fake says that the tests have to catch this hand-in, as a spec check wants to
	// know of a fake. One that the must-pass tests catch by themselves is through
	// then, and nothing else runs for it. The other tests run for the rest, one time
	// in place of two: each is made to fail as its last step, as the rerun gate has
	// it, which says how it went all the same. All of it runs in one place.
	Fake bool
	// MustsOnly has only the must-pass tests run on a fake. The verdict of one that they
	// don't catch then says so (Verdict.MustsOnly).
	MustsOnly bool
	// RerunApart leaves the rerun gate out, for Rerun to run it where the
	// hand-in's code hasn't run yet. The verdict of a hand-in that passed
	// the other gates then waits for AddRerun. The hidden tests come after
	// it, so they run apart too.
	RerunApart bool
	// SkipAnyway are tests that skip on the base too, as SpecBase found them. The
	// second run doesn't look at those again, of the ones that skip with the hand-in.
	SkipAnyway []PackageTests
	// Coverage has the verdict of a hand-in that passed say how much of its
	// new code the tests run. That takes one more run of them, which decides
	// nothing.
	Coverage bool
}

// Check runs the gates in order and returns the verdict. An error means
// the check couldn't run (a bad spec, an unknown commit, no git or go), not
// that the hand-in failed: that is a verdict with Passed false.
//
// The gates: the patch applies to a clean checkout of the base; it changes
// only allowed paths and no protected one, adds no symlink and no
// submodule, and has the locked tests as they were locked, if it is to be
// merged; it adds or changes no dependency the spec doesn't allow;
// then, with the locked tests copied in, every must-pass test reports
// passed, both by themselves and with the others, and every other test in
// the tested packages keeps passing; run again with each made to fail, the
// tests say that they had passed, and the ones that skip do so without the
// hand-in too; and, when the check has the spec's holdout, its hidden tests
// pass too.
func (c Checker) Check(ctx context.Context, in Input) (*Verdict, error) {
	now := c.Now
	if now == nil {
		now = time.Now
	}
	v := &Verdict{
		Task:    in.Spec.Metadata.Name,
		Problem: in.Spec.Spec.Problem,
		Started: now().UTC(),
		Runner:  Runner{Kind: firstOf(in.Runner, "local"), Image: in.Spec.Spec.Tests.Image},
	}
	defer func() { v.Finished = now().UTC() }()
	for _, p := range in.Protected {
		if err := checkPattern(p); err != nil {
			return nil, fmt.Errorf("protected path: %w", err)
		}
	}
	locked, digests, err := in.Spec.lockedFiles()
	if err != nil {
		return nil, err
	}
	v.Spec = SpecDigest{SHA256: in.Spec.SHA256, Tests: digests}
	if in.Fake && (in.RerunApart || in.Holdout != nil) {
		return nil, errors.New("a fake is checked in one go, and never with the hidden tests")
	}
	if in.MustsOnly && !in.Fake {
		return nil, errors.New("only a fake is checked with nothing but the must-pass tests")
	}
	var hidden [][]byte
	if in.Holdout != nil {
		if in.RerunApart {
			return nil, errors.New("the hidden tests run after the second run, so not in a check that leaves that out")
		}
		if err := in.Spec.holds(*in.Holdout); err != nil {
			return nil, err
		}
		if hidden, err = in.Holdout.files(); err != nil {
			return nil, err
		}
	}
	if pin := in.Spec.Spec.Tests.Holdout; pin != "" {
		v.Holdout = &HoldoutDigest{SHA256: pin}
	}

	tmp, err := os.MkdirTemp(c.TempDir, "flyerbase-check-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	repo := firstOf(in.Repo, ".")
	r, err := c.Resolve(ctx, in)
	if err != nil {
		return nil, err
	}
	v.Base, v.Head, v.Patch.SHA256 = r.Base, r.Head, patchSHA(r.Patch)
	patch := r.Patch
	c, genv, err := c.forSpec(in.Spec).goFor(ctx, repo, v.Base, tmp)
	if err != nil {
		return nil, err
	}
	v.Runner.Go, v.Runner.Node = genv.GOVERSION, genv.node

	work, done, err := c.checkout(ctx, repo, v.Base, tmp)
	if err != nil {
		return nil, err
	}
	done = sync.OnceFunc(done)
	defer done()

	// Before any gate: the tested packages must load at the base with this
	// check's Go and modules, or a failure would be the check's, not the
	// hand-in's.
	pkgs := testPackages(in.Spec)
	if in.Holdout != nil {
		pkgs = append(pkgs, in.Holdout.packages()...)
	}
	tested, err := c.baseLoads(ctx, work, tmp, genv, pkgs)
	if err != nil {
		return nil, err
	}

	// Gate 1: the hand-in applies cleanly to the base and changes something.
	if len(bytes.TrimSpace(patch)) == 0 {
		v.add(Gate{Name: GateApply, Detail: "the hand-in changes nothing"})
		return v, nil
	}
	if _, err := c.git(ctx, work, patch, "apply", "--index", "--whitespace=nowarn", "-"); err != nil {
		v.add(Gate{Name: GateApply, Detail: fmt.Sprintf("the patch doesn't apply to %.12s: %v", v.Base, err)})
		return v, nil
	}
	changes, err := c.changes(ctx, work)
	if err != nil {
		return nil, err
	}
	v.Patch.Changed = changes
	if len(changes) == 0 {
		v.add(Gate{Name: GateApply, Detail: "the hand-in changes nothing"})
		return v, nil
	}
	// The locked tests are the same in every hand-in, and a fake leaves them
	// out, so they don't tell one change from another.
	own := append(slices.Clone(diffPatch), "--cached", "HEAD", "--")
	for _, p := range in.Spec.lockedPaths() {
		own = append(own, ":(exclude,literal)"+p)
	}
	change, err := c.git(ctx, work, nil, own...)
	if err != nil {
		return nil, err
	}
	v.Patch.ChangeID = changeID(change)
	v.add(Gate{Name: GateApply, Passed: true})

	// Gate 2: only allowed paths change, and no protected one, and the locked
	// tests come as they were locked. Nothing the hand-in brought has run yet.
	bad := in.Spec.outOfScope(changes, in.Protected)
	altered, left, err := c.lockedInHandIn(ctx, work, in.Spec, locked, changes)
	if err != nil {
		return nil, err
	}
	if len(altered) > 0 {
		bad = append(bad, "changes these locked tests, which have to stay as they were locked: "+strings.Join(altered, ", "))
	}
	if len(left) > 0 && in.PullRequest {
		bad = append(bad, "leaves out these locked tests, which have to be merged with the change: "+strings.Join(left, ", "))
	}
	if len(altered) > 0 || len(left) > 0 && in.PullRequest {
		bad = append(bad, "flyerbase problems add-tests puts the locked tests in their places")
	}
	changed, err := c.changedSince(ctx, work, v.Base, in.Spec, locked)
	if err != nil {
		return nil, err
	}
	if len(changed) > 0 {
		bad = append(bad, fmt.Sprintf("the repository has changed at %s since the task's locked tests were written, and they would undo that: "+
			"no change to the code can mend it, so give the task back with spec_seems_wrong, for tests that start from what is there now", strings.Join(changed, ", ")))
	}
	if len(bad) > 0 {
		v.add(Gate{Name: GateScope, Detail: strings.Join(bad, "; ")})
		return v, nil
	}
	scope := Gate{Name: GateScope, Passed: true}
	if len(left) > 0 {
		scope.Detail = "a pull request also has to bring these locked tests along: " + strings.Join(left, ", ")
	}
	v.add(scope)
	// From here on it is about what the hand-in changes itself.
	changes = in.Spec.withoutLocked(changes)

	// Gate 3: no dependency changes the task doesn't allow. Still nothing
	// the hand-in brought has run.
	allowed, refused, err := c.dependencies(ctx, work, in.Spec, changes)
	if err != nil {
		return nil, err
	}
	if len(refused) > 0 {
		v.add(Gate{Name: GateDependencies, Detail: dependencyDetail(refused)})
		return v, nil
	}
	v.add(Gate{Name: GateDependencies, Passed: true, Detail: dependencyDetail(allowed)})

	// What a reviewer reads first, from the hand-in as it came: none of its
	// code has run yet.
	var places []Place
	if !in.Fake {
		if places, err = c.readFirst(ctx, work, changes, patch, locked); err != nil {
			return nil, err
		}
	}

	// The locked tests go in over whatever is there.
	if err := writeLocked(work, in.Spec, locked); err != nil {
		return nil, err
	}

	// Gates 4 and 5 come from go test runs of the must-pass tests by themselves,
	// and of all tests. What those did to the checkout counts too: the hand-in's
	// code runs now, and could change a file that its patch may not.
	before, err := c.readTree(ctx, work, in.Spec.lockedPaths()...)
	if err != nil {
		return nil, err
	}
	musts, err := c.goTestMusts(ctx, in.Spec, work, filepath.Join(tmp, "musts"), genv)
	if err != nil {
		return nil, err
	}
	if in.Fake {
		musts.changed = before.changed(work)
		if !musts.catches(in.Spec, v) && !in.MustsOnly {
			o, err := c.goTest(ctx, in.Spec, work, tmp, genv, newMarks())
			if err != nil {
				return nil, err
			}
			o.onBase, o.changed = tested.named(testPackages(in.Spec)), before.changed(work)
			done()
			if err := c.judgeRest(ctx, in, v, o, tmp, genv); err != nil {
				return nil, err
			}
		}
		return v, nil
	}
	o, err := c.goTest(ctx, in.Spec, work, tmp, genv, nil)
	if err != nil {
		return nil, err
	}
	o.onBase, o.changed = tested.named(testPackages(in.Spec)), before.changed(work)
	o.judge(in.Spec, v, musts)
	if v.Passed {
		v.ReadFirst = places
	}

	// Gate 6: the results were the tests' own, and no test skips because of
	// the hand-in. It takes a second run, so only a hand-in that passed
	// everything else gets one.
	if v.Passed && !in.RerunApart {
		r, err := c.secondRun(ctx, in, v.Skipped, v.Base, patch, tmp, genv, locked)
		if err != nil {
			return nil, err
		}
		v.setRerun(r)
	}

	// Gate 7: the hidden tests pass too. They run only for a hand-in that
	// passed everything else, so a task's holdout judges as few hand-ins
	// as it can.
	if in.Holdout != nil && v.Passed {
		if err := c.runHoldout(ctx, in, v, repo, patch, tmp, genv, locked, hidden); err != nil {
			return nil, err
		}
	}

	if in.Coverage && v.Passed {
		// The verdict stands without it.
		if r, err := c.coverage(ctx, in, v.Base, patch, tmp, genv, locked); err == nil {
			_ = v.AddCoverage(r, patch)
		}
	}
	return v, nil
}

// lockedInHandIn looks for the locked tests in work, where a hand-in is
// staged. altered are those that the hand-in changes to something other than
// what was locked, and left those that it doesn't touch and that the base
// doesn't have as they were locked.
func (c Checker) lockedInHandIn(ctx context.Context, work string, spec Loaded, locked [][]byte, changes []Change) (altered, left []string, err error) {
	paths := spec.lockedPaths()
	if len(paths) == 0 {
		return nil, nil, nil
	}
	args := []string{"ls-files", "--stage", "-z", "--"}
	for _, p := range paths {
		args = append(args, ":(literal)"+p)
	}
	staged, err := c.git(ctx, work, nil, args...)
	if err != nil {
		return nil, nil, err
	}
	blobs := map[string]string{}
	for entry := range strings.SplitSeq(string(staged), "\x00") {
		// A mode, a blob and a stage, then a tab and the path.
		meta, p, _ := strings.Cut(entry, "\t")
		if f := strings.Fields(meta); len(f) == 3 && strings.HasPrefix(f[0], "100") {
			blobs[p] = f[1]
		}
	}
	for i, p := range paths {
		blob, err := c.git(ctx, work, locked[i], "hash-object", "--stdin")
		if err != nil {
			return nil, nil, err
		}
		switch {
		case blobs[p] == strings.TrimSpace(string(blob)):
		case slices.ContainsFunc(changes, func(ch Change) bool { return ch.Path == p }):
			altered = append(altered, p)
		default:
			left = append(left, p)
		}
	}
	return altered, left, nil
}

// withoutLocked are the changes that a hand-in makes itself, less the locked
// tests that it brings along.
func (l Loaded) withoutLocked(changes []Change) []Change {
	return slices.DeleteFunc(slices.Clone(changes), func(ch Change) bool { return slices.Contains(l.lockedPaths(), ch.Path) })
}

// changes are the files that the hand-in staged in work changes.
func (c Checker) changes(ctx context.Context, work string) ([]Change, error) {
	raw, err := c.git(ctx, work, nil, "diff", "--cached", "--raw", "-z", "--no-renames", "--no-ext-diff", "HEAD")
	if err != nil {
		return nil, err
	}
	return parseRaw(raw)
}

// Resolved is a hand-in pinned down: the commit it is checked against,
// the commit it came as when it came as one, and its patch.
type Resolved struct {
	Base, Head string
	Patch      []byte
}

// Resolve finds the base commit and the hand-in's patch as Check does, so
// that a runner that checks somewhere else, such as the sandbox, can send
// the base and the patch and nothing else of the repository.
func (c Checker) Resolve(ctx context.Context, in Input) (Resolved, error) {
	repo := firstOf(in.Repo, ".")
	base := firstOf(in.Base, in.Spec.Spec.Base, "HEAD")
	var r Resolved
	var err error
	if r.Base, err = c.commit(ctx, repo, base); err != nil {
		return Resolved{}, fmt.Errorf("base %s: %w", base, err)
	}
	if in.Head == "" {
		r.Patch = in.Patch
		return r, nil
	}
	if r.Head, err = c.commit(ctx, repo, in.Head); err != nil {
		return Resolved{}, fmt.Errorf("head %s: %w", in.Head, err)
	}
	fork, err := Fork(ctx, func(ctx context.Context, env []string, args ...string) ([]byte, error) {
		return c.gitWith(ctx, repo, env, nil, args...)
	}, r.Base, r.Head)
	if err != nil {
		return Resolved{}, fmt.Errorf("no merge base for %s and %s: %w", base, in.Head, err)
	}
	r.Patch, err = c.git(ctx, repo, nil, append(slices.Clone(diffPatch), fork, r.Head)...)
	if err != nil {
		return Resolved{}, err
	}
	return r, nil
}

// diffPatch has git write a change as a whole patch, whatever the
// repository's settings say.
var diffPatch = []string{"diff", "--no-ext-diff", "--no-textconv", "--no-color",
	"--binary", "--full-index", "--no-renames", "--src-prefix=a/", "--dst-prefix=b/"}

// changeID is the hash of a patch that diffPatch wrote, less what says
// where in a file a hunk goes and which version of the file it is for. So a
// change keeps its id when its files change elsewhere.
func changeID(patch []byte) string {
	h := sha256.New()
	for line := range bytes.Lines(patch) {
		switch { // a hunk's own lines start with a space, +, - or \
		case bytes.HasPrefix(line, []byte("index ")):
			continue
		case bytes.HasPrefix(line, []byte("@@ ")):
			line = []byte("@@\n")
		}
		h.Write(line)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func patchSHA(patch []byte) string {
	sum := sha256.Sum256(patch)
	return hex.EncodeToString(sum[:])
}

// checkout makes a checkout of commit at c.Work, or at tmp/work if another one
// is there. done removes it.
func (c Checker) checkout(ctx context.Context, repo, commit, tmp string) (work string, done func(), err error) {
	work = filepath.Join(tmp, "work")
	if c.Work != "" {
		if _, err := os.Lstat(c.Work); errors.Is(err, fs.ErrNotExist) {
			work = c.Work
		}
	}
	done, err = c.Checkout(ctx, repo, commit, work)
	return work, done, err
}

// checkoutTries is how often a check tries to add its worktree.
const checkoutTries = 3

// Checkout makes a checkout of commit at work, where there is nothing yet. It
// is a detached worktree of repo, or, where nothing may write into repo's .git, a
// clone that shares repo's objects: the sandboxes in which some agents run their
// commands keep .git as it is.
//
// done removes it, and nothing else: git worktree prune would also take a
// worktree that another check in the same repository is only just adding, which
// has no gitdir file yet. Git's own clean-up can do the same, so a worktree that
// couldn't be added is tried again.
func (c Checker) Checkout(ctx context.Context, repo, commit, work string) (done func(), err error) {
	for range checkoutTries {
		if _, err = c.git(ctx, repo, nil, "worktree", "add", "--quiet", "--detach", work, commit); err == nil {
			return func() {
				_, _ = c.git(context.WithoutCancel(ctx), repo, nil, "worktree", "remove", "--force", work)
			}, nil
		}
		if ctx.Err() != nil {
			break
		}
	}
	remove := func() { _ = os.RemoveAll(work) }
	remove() // what a worktree left that couldn't be added
	if c.shareAt(ctx, repo, commit, work) != nil {
		remove()
		return nil, fmt.Errorf("checkout of %s: %w", commit, err)
	}
	return remove, nil
}

// shareAt clones repo to work, with commit checked out, and writes nothing into
// repo: the clone reads the objects from there.
func (c Checker) shareAt(ctx context.Context, repo, commit, work string) error {
	dir, err := c.git(ctx, repo, nil, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return err
	}
	if _, err := c.git(ctx, repo, nil, "clone", "--quiet", "--shared", "--no-checkout", "--", strings.TrimSpace(string(dir)), work); err != nil {
		return err
	}
	_, err = c.git(ctx, work, nil, "checkout", "--quiet", "--detach", commit)
	return err
}

// lockedTests holds "./package TestName" for each test that a locked file
// declares.
func (l Loaded) lockedTests() map[string]bool {
	out := map[string]bool{}
	for _, f := range l.Spec.Tests.Files {
		for _, name := range testsIn(filepath.Join(l.Dir, filepath.FromSlash(f.Source))) {
			out[l.PackageOf(f.Path)+" "+name] = true
		}
	}
	return out
}

// lockedPaths are the paths of the locked tests.
func (l Loaded) lockedPaths() []string {
	out := make([]string, len(l.Spec.Tests.Files))
	for i, f := range l.Spec.Tests.Files {
		out[i] = f.Path
	}
	return out
}

// AddTests puts the spec's locked tests in their places in the repository
// that dir is in, over whatever is there, and returns their paths. A
// contributor starts from them, and hands them in with the change. changed are
// those of the paths where the newest commit has something else than what the
// tests were written to take the place of. A check refuses every hand-in to the
// task if that is the repository's own, and not an earlier version of the tests.
func (c Checker) AddTests(ctx context.Context, dir string, spec Loaded) (paths, changed []string, err error) {
	locked, _, err := spec.lockedFiles()
	if err != nil {
		return nil, nil, err
	}
	out, err := c.git(ctx, dir, nil, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, nil, err
	}
	top := strings.TrimRight(string(out), "\r\n")
	if changed, err = c.changedSince(ctx, top, "HEAD", spec, locked); err != nil {
		return nil, nil, err
	}
	return spec.lockedPaths(), changed, writeLocked(top, spec, locked)
}

// writeLocked copies the locked tests into work, over whatever is there.
func writeLocked(work string, spec Loaded, locked [][]byte) error {
	for i, f := range spec.Spec.Tests.Files {
		if err := writeInside(work, f.Path, locked[i]); err != nil {
			return fmt.Errorf("locked test %s: %w", f.Path, err)
		}
	}
	return nil
}

// goTest runs the spec's packages once in work. With marks, it has every
// test fail as its last step.
func (c Checker) goTest(ctx context.Context, spec Loaded, work, tmp string, genv goEnvVars, m *marks) (outcome, error) {
	return c.runTests(ctx, work, tmp, genv, testsToRun{pkgs: testPackages(spec), timeout: spec.Timeout, marks: m})
}

// goTestMusts runs the spec's must-pass tests once in work, and no other tests
// of their packages. They get a home and a temporary directory of their own
// below dir, so nothing that they leave there helps the runs after this one.
func (c Checker) goTestMusts(ctx context.Context, spec Loaded, work, dir string, genv goEnvVars) (outcome, error) {
	r := testsToRun{timeout: spec.Timeout, only: topTests(spec.Spec.Tests.MustPass)}
	for _, m := range spec.Spec.Tests.MustPass {
		if !slices.Contains(r.pkgs, m.Package) {
			r.pkgs = append(r.pkgs, m.Package)
		}
	}
	return c.runTests(ctx, work, dir, genv, r)
}

// testsToRun is what one go test runs.
type testsToRun struct {
	pkgs []string
	// timeout is how long each test binary may take.
	timeout time.Duration
	// only are the top-level tests to run, or none for all of them.
	only []string
	// marks, if set, have every test fail as its last step.
	marks *marks
	// cover are packages whose code the run covers, and profile the file that
	// says which of it ran.
	cover   []string
	profile string
}

// madeToFail is r with every test made to fail as its last step.
func (r testsToRun) madeToFail() testsToRun {
	r.marks = newMarks()
	return r
}

// runTests runs go test once in work. The outcome also lists the tests
// that each package's test files declare, so one that never reports is
// caught.
func (c Checker) runTests(ctx context.Context, work, tmp string, genv goEnvVars, r testsToRun) (outcome, error) {
	if c.node {
		return c.runNode(ctx, work, tmp, genv, r)
	}
	env, err := c.testEnv(genv, tmp)
	if err != nil {
		return outcome{}, err
	}
	mod, err := c.moduleAt(work)
	if err != nil {
		return outcome{}, err
	}
	files := c.testFiles(ctx, work, env, r.pkgs)

	limit := r.timeout + buildAllowance
	rctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	args := []string{"test", "-json", "-count=1", "-parallel", strconv.Itoa(atOnce), "-timeout", r.timeout.String()}
	if len(r.only) > 0 {
		args = append(args, "-run", onlyTests(r.only))
	}
	if r.marks != nil {
		dir := filepath.Join(tmp, "made-to-fail")
		defer func() { _ = os.RemoveAll(dir) }()
		overlay, err := r.marks.overlay(dir, files)
		if err != nil {
			return outcome{}, err
		}
		args = append(args, "-overlay", overlay)
	}
	if len(r.cover) > 0 {
		args = append(args, "-coverpkg", strings.Join(r.cover, ","), "-coverprofile", r.profile)
	}
	args = append(args, r.pkgs...)
	cmd := exec.CommandContext(rctx, firstOf(c.Go, "go"), args...)
	// WaitDelay also bounds the wait for output from a process a test
	// started and left behind, which may hold go test's stdout open.
	cmd.Dir, cmd.Env, cmd.WaitDelay = work, env, 10*time.Second
	var stderr tail
	cmd.Stderr = writerFunc(func(p []byte) (int, error) { stderr.add(string(p)); return len(p), nil })
	pr, pw := io.Pipe()
	cmd.Stdout = pw
	type parsed struct {
		run *goTestRun
		err error
	}
	done := make(chan parsed, 1)
	go func() {
		run, err := parseGoTest(pr, r.marks)
		_, _ = io.Copy(io.Discard, pr)
		done <- parsed{run, err}
	}()
	inGroup(cmd)
	if err := cmd.Start(); err != nil {
		_ = pw.Close()
		<-done
		return outcome{}, fmt.Errorf("go test: %w", err)
	}
	_ = cmd.Wait() // a failing test is a verdict, not an error
	killGroup(cmd)
	_ = pw.Close()
	res := <-done
	if res.err != nil {
		return outcome{}, fmt.Errorf("reading go test output: %w", res.err)
	}
	o := outcome{
		mod: mod, run: res.run, declared: declaredTests(files), examples: examples(files), stderr: stderr.String(),
		only: r.only, timeout: r.timeout, marks: r.marks,
	}
	if errors.Is(rctx.Err(), context.DeadlineExceeded) {
		o.killedAfter = limit
	}
	return o, nil
}

// outcome is one go test run and what the checker knows about it.
type outcome struct {
	mod      string
	run      *goTestRun
	declared map[string][]string                 // tests found in each package's test files
	examples map[string]map[string]outputComment // by package and name
	stderr   string
	// only are the top-level tests that the run was for, or none for all.
	only    []string
	timeout time.Duration
	// killedAfter is set when go test as a whole ran out of time.
	killedAfter time.Duration
	// marks are set when every test was made to fail as its last step.
	marks *marks
	// onBase are the spec's packages that have test files on the base, by
	// import path, and changed the files of the checkout that the run
	// changed. Only a hand-in's run has them.
	onBase, changed []string
	// node says that Node's test runner ran them.
	node bool
}

// runner and program are what ran the tests, and what each package's run in.
func (o outcome) runner() string {
	if o.node {
		return "node --test"
	}
	return "go test"
}

func (o outcome) program() string {
	if o.node {
		return "the test file's process"
	}
	return "the test binary"
}

// isFor says whether a test of the package ip was a part of the run.
func (o outcome) isFor(ip, name string) bool {
	top, _, _ := strings.Cut(name, "/")
	return o.covers(ip) && (len(o.only) == 0 || slices.Contains(o.only, top))
}

// covers says whether the package ip was a part of the run.
func (o outcome) covers(ip string) bool {
	_, there := o.declared[ip]
	return there || len(o.only) == 0
}

// maxNoted is how many files a note names.
const maxNoted = 10

// judge adds the must-pass and keep-passing gates, by a run of all tests and by
// musts, one of the must-pass tests by themselves.
func (o outcome) judge(spec Loaded, v *Verdict, musts outcome) {
	o.judgeMusts(spec, v, &musts)
	o.judgeOthers(spec, v)
}

// catches judges a fake by a run of the must-pass tests by themselves, and says
// whether that is all there is to say of it. The other tests haven't run then, so
// the verdict has a keep-passing gate only if something fails it already, as when
// the fake doesn't build.
func (o outcome) catches(spec Loaded, v *Verdict) bool {
	o.judgeMusts(spec, v, nil)
	o.judgeOthers(spec, v)
	if last := len(v.Gates) - 1; v.Gates[last].Passed {
		v.Gates = v.Gates[:last]
	}
	return !v.Passed
}

// judgeMusts adds the must-pass gate. Each must-pass test has to report
// passed, and if there is a run of those tests by themselves, there too: one
// that passes only with the others lives on something that they leave behind.
func (o outcome) judgeMusts(spec Loaded, v *Verdict, alone *outcome) {
	g := Gate{Name: GateMustPass, Passed: true}
	var why []string
	for _, m := range spec.Spec.Tests.MustPass {
		for i, name := range m.Tests {
			r, when := o.mustPass(m.Package, name), ""
			if alone != nil && r.Result == "pass" {
				if x := alone.mustPass(m.Package, name); x.Result != "pass" {
					r, when = x, " (when the must-pass tests ran by themselves: with the others it passed)"
				}
			}
			if r.Result != "pass" {
				g.Passed = false
				failed := fmt.Sprintf("%s %s %s%s", m.Package, name, o.describe(r), when)
				if i == 0 && r.BuildError != "" {
					failed += ": " + r.BuildError
				}
				why = append(why, failed)
			}
			v.Tests = append(v.Tests, r)
		}
	}
	v.Demo = o.shown(spec)
	if o.killedAfter > 0 {
		g.Passed = false
		why = append(why, o.killed())
	} else if alone != nil && alone.killedAfter > 0 {
		g.Passed = false
		why = append(why, alone.killed()+" (when the must-pass tests ran by themselves)")
	}
	g.Detail = strings.Join(why, "; ")
	v.add(g)
}

// mustPass is how a must-pass test went.
func (o outcome) mustPass(pkg, name string) TestResult {
	p := o.run.pkgs[importPath(o.mod, pkg)]
	r := TestResult{Package: pkg, Test: name, BuildError: o.run.buildError(p)}
	var t *testRun
	r.Result, t = resultOf(p, name)
	if t != nil && t.result != "" {
		r.Elapsed = t.elapsed
	}
	if t != nil && r.Result != "pass" {
		r.Output = t.output.String()
	}
	if p != nil && r.Result == "missing" {
		r.crash = p.crash()
	}
	return r
}

func (o outcome) killed() string {
	return fmt.Sprintf("%s didn't finish within %s and was stopped", o.runner(), o.killedAfter)
}

// judgeOthers adds the keep-passing gate. Every test that the run was for, and
// that isn't a must-pass one, has to report a result and not fail, and each
// package has to build and finish, those that had tests on the base included.
// The run may change no file of the checkout.
func (o outcome) judgeOthers(spec Loaded, v *Verdict) {
	musts := map[string]map[string]bool{}
	for ip, names := range o.mustTests(spec) {
		musts[ip] = map[string]bool{}
		for _, name := range names {
			musts[ip][name] = true
		}
	}
	v.Skipped, v.FailedPackages, v.Others = nil, nil, nil
	var notes []string
	ips := make([]string, 0, len(o.run.pkgs)+len(o.declared))
	seen := map[string]bool{}
	for _, set := range [][]string{slices.Collect(maps.Keys(o.run.pkgs)), slices.Collect(maps.Keys(o.declared)), o.onBase} {
		for _, ip := range set {
			if !seen[ip] {
				seen[ip] = true
				ips = append(ips, ip)
			}
		}
	}
	sort.Strings(ips)
	for _, ip := range ips {
		if note := o.packageNote(ip, musts[ip]); note != "" {
			notes = append(notes, note)
			v.FailedPackages = append(v.FailedPackages, relPackage(o.mod, ip))
		}
		for i, name := range o.others(ip, musts[ip]) {
			if i > 0 && len(v.Others) >= maxOthers {
				break
			}
			_, t := resultOf(o.run.pkgs[ip], name)
			v.Others = append(v.Others, TestResult{Package: relPackage(o.mod, ip), Test: name, Result: "fail", Elapsed: t.elapsed, Output: t.output.String()})
		}
		if names := o.having(o.run.pkgs[ip], "skip"); len(names) > 0 {
			v.Skipped = append(v.Skipped, PackageTests{Package: relPackage(o.mod, ip), Tests: names})
		}
	}
	if len(o.run.pkgs) == 0 {
		notes = append(notes, o.runner()+" ran no package: "+strings.TrimSpace(o.stderr))
	}
	if len(o.changed) > 0 {
		notes = append(notes, fmt.Sprintf("the run changed %s, and a hand-in's code may change no file of the repository while its tests run",
			listSome(o.changed, maxNoted)))
	}
	if o.killedAfter > 0 {
		notes = append(notes, o.killed())
	}
	v.add(Gate{Name: GateKeepPassing, Passed: len(notes) == 0, Detail: strings.Join(notes, "; ")})
}

// mustTests are the spec's must-pass tests by import path.
func (o outcome) mustTests(spec Loaded) map[string][]string {
	out := map[string][]string{}
	for _, m := range spec.Spec.Tests.MustPass {
		ip := importPath(o.mod, m.Package)
		out[ip] = append(out[ip], m.Tests...)
	}
	return out
}

// allTests are the must-pass tests and all others that the tested packages
// declare, by import path.
func (o outcome) allTests(spec Loaded) map[string][]string {
	out := o.mustTests(spec)
	for ip, names := range o.declared {
		for _, name := range names {
			if !slices.Contains(out[ip], name) {
				out[ip] = append(out[ip], name)
			}
		}
	}
	return out
}

// packageNote says why a tested package fails the keep-passing gate, or
// returns "" if it doesn't. Must-pass tests are judged by their own gate.
func (o outcome) packageNote(ip string, musts map[string]bool) string {
	rel := relPackage(o.mod, ip)
	p := o.run.pkgs[ip]
	if p == nil {
		if len(o.run.pkgs) == 0 {
			return "" // reported once for the whole run
		}
		if o.declared[ip] == nil {
			return rel + " never ran: it has tests on the base, but with the hand-in go no longer finds it, as when its directory gets a go.mod of its own"
		}
		return rel + " never ran"
	}
	if p.failedBuild != "" {
		return rel + " didn't build" + o.run.buildOutput(p)
	}
	if p.timedOut {
		names := p.unfinished()
		if o.marks != nil && len(names) > 0 && !slices.ContainsFunc(names, func(name string) bool { return !musts[name] && !related(name, musts) }) {
			return "" // the rerun gate names a must-pass test that ended by itself, and not here
		}
		return fmt.Sprintf("%s hit the %s timeout while running %s", rel, o.timeout, firstOf(strings.Join(names, ", "), "its tests"))
	}
	if others := o.others(ip, musts); len(others) > 0 {
		return rel + ": " + strings.Join(others, ", ") + " failed"
	}
	var missing []string
	for _, name := range o.declared[ip] {
		if len(o.only) > 0 && !slices.Contains(o.only, name) {
			continue
		}
		if t := p.tests[name]; !musts[name] && (t == nil || t.result == "") {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		note := rel + ": " + strings.Join(missing, ", ") + " reported no result, so " + o.program() + " exited before they were done"
		if why := p.crash(); why != "" {
			note += ": " + why
		}
		return note
	}
	if p.result == "fail" && !anyFailed(p) {
		return rel + " failed outside any test: " + strings.TrimSpace(p.output.String())
	}
	if p.result == "" {
		return rel + " never finished"
	}
	return ""
}

// others are the failed tests of a package that ran to its end, but for musts.
func (o outcome) others(ip string, musts map[string]bool) []string {
	p := o.run.pkgs[ip]
	if p == nil || p.timedOut {
		return nil
	}
	return o.otherFailures(p, musts)
}

// otherFailures lists, sorted, the failed tests in p that aren't in except, nor
// a parent or subtest of one: a failing subtest fails its parent too, and both
// are that one test's failure.
func (o outcome) otherFailures(p *pkgRun, except map[string]bool) []string {
	return slices.DeleteFunc(o.having(p, "fail"), func(name string) bool { return except[name] || related(name, except) })
}

// having lists, sorted, the tests and subtests in p that have this result.
func (o outcome) having(p *pkgRun, result string) []string {
	var out []string
	if p != nil {
		for name := range p.tests {
			if r, _ := o.result(p, name); r == result {
				out = append(out, name)
			}
		}
	}
	sort.Strings(out)
	return out
}

// result is a test's result, as resultOf gives it. In a run that made every
// test fail, it is what the test's mark says of how it had gone until then,
// or forged when the test reported anything but a failure. An example's mark
// can't say how it goes, but go test does, in what follows it.
func (o outcome) result(p *pkgRun, name string) (string, *testRun) {
	r, t := resultOf(p, name)
	if o.marks == nil || t == nil || t.result == "" {
		return r, t
	}
	if top, _, sub := strings.Cut(name, "/"); sub && !t.itself {
		// A subtest isn't made to fail itself. What it reported holds as
		// long as the test it is in made it to its last step.
		if whole, _ := o.result(p, top); whole != "pass" && whole != "fail" && whole != "skip" {
			return whole, t
		}
		return r, t
	}
	switch {
	case r != "fail":
		return resultForged, t
	case t.mark == o.marks.passed:
		if c, ok := o.examples[p.path][name]; ok && !c.holds(t.after.String()) {
			return "fail", t
		}
		return "pass", t
	case t.mark == o.marks.skipped:
		return "skip", t
	}
	return "fail", t
}

// resultOf is a test's result in a package's run: pass, fail or skip as
// the test reported it, build-failed, timeout, or missing when nothing was
// reported. It also returns the test's run, if there is one.
func resultOf(p *pkgRun, name string) (string, *testRun) {
	t := testOf(p, name)
	switch {
	case p != nil && p.failedBuild != "":
		return "build-failed", t
	case t != nil && t.result != "":
		return t.result, t
	case p != nil && p.timedOut:
		return "timeout", t
	}
	return "missing", t
}

func testOf(p *pkgRun, name string) *testRun {
	if p == nil {
		return nil
	}
	return p.tests[name]
}

func anyFailed(p *pkgRun) bool {
	for _, t := range p.tests {
		if t.result == "fail" {
			return true
		}
	}
	return false
}

func (o outcome) describe(r TestResult) string {
	switch r.Result {
	case "fail":
		return "failed"
	case "skip":
		return "was skipped, and a skip doesn't count"
	case "build-failed":
		return "didn't build"
	case "timeout":
		return fmt.Sprintf("didn't finish within the %s timeout", o.timeout)
	}
	if r.crash != "" {
		return "reported no result, since " + o.program() + " crashed: " + r.crash
	}
	return "reported no result: it doesn't exist, or " + o.program() + " exited before it was done"
}

// outOfScope lists why each change the task doesn't allow is refused, but for
// the locked tests, which a hand-in may bring along (lockedInHandIn).
func (l Loaded) outOfScope(changes []Change, extra []string) []string {
	var bad []string
	for _, ch := range changes {
		switch {
		case ch.Mode == "120000":
			bad = append(bad, ch.Path+" is a symlink, and hand-ins may not add one")
		case ch.Mode == "160000" || ch.oldMode == "160000":
			bad = append(bad, ch.Path+" is a submodule, and hand-ins may not change one")
		case slices.Contains(l.lockedPaths(), ch.Path):
		case l.Protected(ch.Path) || matchAny(extra, ch.Path):
			why := ch.Path + " is protected"
			if ch.Status == "A" && matchAny(l.testPaths(), ch.Path) {
				why += ": a new test or testdata file can only come with the task's locked tests"
			}
			bad = append(bad, why)
		case !l.Allowed(ch.Path):
			bad = append(bad, ch.Path+" is outside the allowed paths")
		}
	}
	return bad
}

func matchAny(patterns []string, name string) bool {
	for _, p := range patterns {
		if Match(p, name) {
			return true
		}
	}
	return false
}

// parseRaw reads `git diff --raw -z --no-renames` output.
func parseRaw(b []byte) ([]Change, error) {
	parts := bytes.Split(b, []byte{0})
	var out []Change
	for i := 0; i+1 < len(parts); i += 2 {
		meta := string(parts[i])
		if meta == "" {
			break
		}
		f := strings.Fields(strings.TrimPrefix(meta, ":"))
		if len(f) < 5 || f[4] == "" {
			return nil, fmt.Errorf("unexpected git diff --raw line %q", meta)
		}
		mode := f[1]
		if strings.Trim(mode, "0") == "" {
			mode = ""
		}
		out = append(out, Change{Path: string(parts[i+1]), Status: f[4][:1], Mode: mode, oldMode: f[0]})
	}
	return out, nil
}

// writeInside writes rel under root without following a symlink on the
// way, creating directories as needed.
func writeInside(root, rel string, data []byte) error {
	dir := root
	segs := strings.Split(rel, "/")
	for _, s := range segs[:len(segs)-1] {
		dir = filepath.Join(dir, s)
		fi, err := os.Lstat(dir)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			if err := os.Mkdir(dir, 0o755); err != nil {
				return err
			}
		case err != nil:
			return err
		case !fi.IsDir():
			return fmt.Errorf("%s is not a plain directory", dir)
		}
	}
	dst := filepath.Join(root, filepath.FromSlash(rel))
	if fi, err := os.Lstat(dst); err == nil && !fi.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", rel)
	}
	return os.WriteFile(dst, data, 0o644)
}

// TestPackages lists the packages whose tests a check of the spec runs.
func (l Loaded) TestPackages() []string { return testPackages(l) }

// testPackages lists the packages to test, must-pass ones first, once each.
func testPackages(l Loaded) []string {
	var out []string
	seen := map[string]bool{}
	add := func(p string) {
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	for _, m := range l.Spec.Tests.MustPass {
		add(m.Package)
	}
	for _, p := range l.Spec.Tests.KeepPassing {
		add(p)
	}
	return out
}

// moduleAt is the path of the module at the root of work. Node's packages have none in common.
func (c Checker) moduleAt(work string) (string, error) {
	if c.node {
		return "", nil
	}
	gomod, err := os.ReadFile(filepath.Join(work, "go.mod"))
	if err != nil {
		return "", fmt.Errorf("the base has no go.mod at its root: %w", err)
	}
	return modulePath(gomod), nil
}

// modulePath reads the module path from a go.mod file.
func modulePath(gomod []byte) string {
	for _, line := range strings.Split(string(gomod), "\n") {
		rest, ok := strings.CutPrefix(strings.TrimSpace(line), "module")
		if !ok || (rest != "" && rest[0] != ' ' && rest[0] != '\t') {
			continue
		}
		m := strings.TrimSpace(rest)
		if i := strings.Index(m, "//"); i >= 0 {
			m = strings.TrimSpace(m[:i])
		}
		if u, err := strconv.Unquote(m); err == nil {
			m = u
		}
		return m
	}
	return ""
}

func importPath(mod, pkg string) string {
	if pkg == "." {
		return mod
	}
	return mod + "/" + strings.TrimPrefix(pkg, "./")
}

func relPackage(mod, ip string) string {
	if ip == mod {
		return "."
	}
	if rest, ok := strings.CutPrefix(ip, mod+"/"); ok {
		return "./" + rest
	}
	return ip
}

type goEnvVars struct {
	GOPATH, GOMODCACHE, GOCACHE, GOVERSION, GOROOT, CGO_ENABLED string //nolint:revive // go env's own names
	// missing is why the go that go.mod asks for can't be had here.
	missing string
	// node is the version of Node, for a spec whose tests run there.
	node string
}

// goEnv asks the host's go where its caches are, so the scrubbed test
// environment can reuse them. set is added to the caller's environment.
func (c Checker) goEnv(ctx context.Context, dir string, set ...string) (goEnvVars, error) {
	cmd := exec.CommandContext(ctx, firstOf(c.Go, "go"), "env", "-json", "GOPATH", "GOMODCACHE", "GOCACHE", "GOVERSION", "GOROOT", "CGO_ENABLED")
	cmd.Dir = dir
	cmd.Env = append(append(os.Environ(), "GOWORK=off"), set...)
	out, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && len(bytes.TrimSpace(exit.Stderr)) > 0 {
			said := strings.Split(strings.TrimSpace(string(exit.Stderr)), "\n")
			return goEnvVars{}, errors.New(cutLine(said[len(said)-1], maxBuildError))
		}
		return goEnvVars{}, fmt.Errorf("go env: %w", err)
	}
	var g goEnvVars
	if err := json.Unmarshal(out, &g); err != nil {
		return goEnvVars{}, fmt.Errorf("go env: %w", err)
	}
	return g, nil
}

// NoGoTelemetry turns Go's telemetry off for commands whose home directory is
// home. In a new home, the first go command otherwise starts a process that can
// outlive it and put the home back after whoever made it removed it. No
// variable turns that off, only a file where Go keeps its settings.
func NoGoTelemetry(home string) error {
	dir := filepath.Join(home, ".config", "go", "telemetry")
	if runtime.GOOS == "darwin" {
		dir = filepath.Join(home, "Library", "Application Support", "go", "telemetry")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "mode"), []byte("off"), 0o600)
}

// testEnv is the environment tests run in: nothing from the caller's
// environment but the path, the locale and the C compilers, so no token or
// key reaches code the hand-in brought. Modules come only from the local
// cache, and the toolchain is the one installed.
func (c Checker) testEnv(g goEnvVars, tmp string) ([]string, error) {
	home, tmpdir := filepath.Join(tmp, "home"), filepath.Join(tmp, "tmp")
	for _, d := range []string{home, tmpdir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	if err := NoGoTelemetry(home); err != nil {
		return nil, err
	}
	env := []string{
		"HOME=" + home, "TMPDIR=" + tmpdir,
		"GOPATH=" + g.GOPATH, "GOMODCACHE=" + g.GOMODCACHE, "GOCACHE=" + g.GOCACHE, "CGO_ENABLED=" + g.CGO_ENABLED,
		"GOENV=off", "GOPROXY=off", "GOSUMDB=off", "GOTOOLCHAIN=local", "GOWORK=off",
	}
	for _, k := range []string{"PATH", "LANG", "LC_ALL", "TZ", "CC", "CXX"} {
		if val, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+val)
		}
	}
	return append(env, c.Env...), nil
}

func (c Checker) commit(ctx context.Context, repo, rev string) (string, error) {
	if strings.HasPrefix(rev, "-") {
		return "", errors.New("a revision can't start with -")
	}
	out, err := c.git(ctx, repo, nil, "rev-parse", "--verify", "--quiet", rev+"^{commit}")
	switch {
	case ctx.Err() != nil:
		return "", ctx.Err()
	case err != nil:
		return "", errors.New("not a commit in " + repo)
	}
	return strings.TrimSpace(string(out)), nil
}

// git runs git in dir with hooks off, so checking out a hand-in runs
// nothing it brought.
func (c Checker) git(ctx context.Context, dir string, stdin []byte, args ...string) ([]byte, error) {
	return c.gitWith(ctx, dir, nil, stdin, args...)
}

// gitWith is git with more environment.
func (c Checker) gitWith(ctx context.Context, dir string, env []string, stdin []byte, args ...string) ([]byte, error) {
	full := append([]string{"-c", "core.hooksPath=/dev/null", "-c", "core.quotepath=off", "-C", dir}, args...)
	cmd := exec.CommandContext(ctx, firstOf(c.Git, "git"), full...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	cmd.Env = append(append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C"), env...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > keepBytes {
			msg = msg[:keepBytes] + "…"
		}
		return out, fmt.Errorf("git %s: %s", args[0], firstOf(msg, err.Error()))
	}
	return out, nil
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func firstOf(s ...string) string {
	for _, x := range s {
		if x != "" {
			return x
		}
	}
	return ""
}
