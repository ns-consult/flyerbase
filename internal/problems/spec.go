// Package problems checks hand-ins to shared problems: small tasks whose
// tests are locked before anyone works on them, so that only checks a
// contributor can't change decide whether a hand-in counts. See
// docs/problems.md and ADR-0017.
package problems

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
)

// APIVersion and Kind identify a task spec file.
const (
	APIVersion = "flyerbase.dev/v1alpha1"
	Kind       = "ProblemTask"
)

// DefaultTimeout and MaxTimeout bound how long each test binary may run.
const (
	DefaultTimeout = 10 * time.Minute
	MaxTimeout     = time.Hour
)

// MaxTitle is the most characters in a task's or a problem's title, and MaxSays in the
// sentences for whoever approves a change.
const (
	MaxTitle = 120
	MaxSays  = 300
)

// testPaths are where Go tests and what they read are. No build of the
// repository's own programs takes such a file in.
var testPaths = []string{"**/*_test.go", "**/testdata/**"}

// DefaultProtected are paths no hand-in may change, whatever the task
// allows: tests and their fixtures belong to the spec, and CI belongs to the
// repository. A task's locked test paths are protected too.
var DefaultProtected = append(slices.Clone(testPaths), ".github/**")

// ErrSpec marks a task spec that can't be checked against: it doesn't
// validate, or a locked test file doesn't match its pinned hash.
var ErrSpec = errors.New("task spec")

// Task is a task spec: what a hand-in must make pass and what it may touch.
type Task struct {
	v1alpha1.TypeMeta `json:",inline"`
	Metadata          v1alpha1.ObjectMeta `json:"metadata"`
	Spec              TaskSpec            `json:"spec"`
}

// TaskSpec is the body of a task spec.
type TaskSpec struct {
	// Problem names the problem the task belongs to.
	Problem string `json:"problem,omitempty"`
	// Title is the task in a few words, for lists and the problem's map. A
	// task whose spec gives none is titled by its objective.
	Title string `json:"title,omitempty"`
	// Area is a short label that groups related tasks of a problem, such as
	// checker or desk.
	Area string `json:"area,omitempty"`
	// Says is one sentence for whoever approves the finished change: what
	// people notice of it. Without one, they read the objective.
	Says string `json:"says,omitempty"`
	// Demo shows them the change, before and after it.
	Demo *Demo `json:"demo,omitempty"`
	// Brief is what the task asks for. The checker ignores it; spec checks
	// map its clauses to tests.
	Brief Brief `json:"brief,omitempty"`
	// Base is the commit the spec was written against, used when a check
	// names no base.
	Base string `json:"base,omitempty"`
	// AllowedPaths are the only paths a hand-in may change: slash-separated
	// globs in which a ** segment matches any number of directories.
	AllowedPaths []string `json:"allowedPaths"`
	// ProtectedPaths are protected on top of DefaultProtected and the
	// locked tests' own paths.
	ProtectedPaths []string `json:"protectedPaths,omitempty"`
	// AllowDependencies are the modules and packages a hand-in may add to a
	// go.mod or a package.json, or change the version of: a name, or a
	// prefix ending in /... that matches the name and everything under it,
	// such as golang.org/x/... or @types/... . By default a hand-in changes
	// no dependency.
	AllowDependencies []string `json:"allowDependencies,omitempty"`
	// Tests are the locked tests and what must pass.
	Tests Tests `json:"tests"`
	// Timeout is how long each test binary may run (go test -timeout),
	// 10m by default and at most 1h.
	Timeout string `json:"timeout,omitempty"`
}

// Brief is the task's objective and its "done when" clauses.
type Brief struct {
	Objective string   `json:"objective,omitempty"`
	DoneWhen  []Clause `json:"doneWhen,omitempty"`
}

// Clause is one "done when" condition, and the must-pass tests that check
// it.
type Clause struct {
	ID   string `json:"id"`
	Text string `json:"text"`
	// Tests name must-pass tests, as in mustPass. Spec checks list a
	// clause that names none.
	Tests []string `json:"tests,omitempty"`
}

// Demo is a must-pass test that prints what a person should see. Whoever approves a
// change that passed gets what it printed on the base and with the change.
type Demo struct {
	// Watch says in a sentence what to look at.
	Watch string `json:"watch"`
	// Package and Test name the test, as mustPass does.
	Package string `json:"package"`
	Test    string `json:"test"`
}

// Tests names the locked test files and the results a hand-in needs.
type Tests struct {
	// Runner is what runs the tests and says how they went: go, the default, or node for
	// Node's own test runner.
	Runner string `json:"runner,omitempty"`
	// Image pins the image a sandboxed check runs in. A local check records
	// it and uses the host's toolchain.
	Image string `json:"image,omitempty"`
	// Files are the locked test files. The checker copies them into the
	// checkout after the hand-in is applied.
	Files []LockedFile `json:"files,omitempty"`
	// MustPass are the tests that must start passing.
	MustPass []PackageTests `json:"mustPass"`
	// KeepPassing are package patterns, such as ./internal/erasure/...,
	// whose tests must keep passing.
	KeepPassing []string `json:"keepPassing,omitempty"`
	// Holdout pins the task's holdout, hidden tests that live outside the
	// repository, by the hex sha256 of its file. Contributors never see
	// it: a check that has it runs its tests too.
	Holdout string `json:"holdout,omitempty"`
}

// LockedFile is one locked test file.
type LockedFile struct {
	// Path is where the checker puts the file, relative to the repository.
	Path string `json:"path"`
	// Source holds the file's locked content, relative to the spec file.
	Source string `json:"source"`
	// SHA256 is the hex sha256 of Source, pinned when the spec is locked.
	SHA256 string `json:"sha256"`
	// Replaces is the file that the repository has at Path, by its hex sha256, if
	// this one takes its place. Nothing else may be there: whatever somebody put
	// into it that the spec's writer hasn't seen would be gone.
	Replaces string `json:"replaces,omitempty"`
	// Drops are the tests of that file that this task takes away.
	Drops *Dropped `json:"drops,omitempty"`
}

// Dropped are tests of the repository's own that go away with a task, and why, in a
// sentence for whoever approves its change.
type Dropped struct {
	Tests []string `json:"tests"`
	Why   string   `json:"why"`
}

// PackageTests are tests in one package that must report passed.
type PackageTests struct {
	// Package is relative to the repository, such as ./internal/erasure.
	Package string `json:"package"`
	// Tests are test names; a subtest is TestName/subtest.
	Tests []string `json:"tests"`
}

// Loaded is a task spec read from a file and validated.
type Loaded struct {
	Task
	// File is the spec file as given; Dir is where locked sources live.
	File, Dir string
	// SHA256 is the hex sha256 of the spec file.
	SHA256 string
	// Timeout is Spec.Timeout parsed, or DefaultTimeout.
	Timeout time.Duration
	// Story tells the spec's demo to somebody who doesn't know the item, if it has one.
	Story *Story
}

var (
	nameRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
	testRE = regexp.MustCompile(`^(Test|Example|Fuzz)\S*$`)
	hexRE  = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// Load reads and validates a task spec. Unknown fields are errors, so a
// typo can't quietly loosen a check.
func Load(file string) (Loaded, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return Loaded{}, err
	}
	return Parse(file, b)
}

// Parse validates a task spec read from elsewhere, such as the body the
// desk stores with a spec; file names it and places its locked sources.
func Parse(file string, b []byte) (Loaded, error) {
	var t Task
	if err := yaml.UnmarshalStrict(b, &t); err != nil {
		return Loaded{}, fmt.Errorf("%w %s: %w", ErrSpec, file, err)
	}
	sum := sha256.Sum256(b)
	l := Loaded{Task: t, File: file, Dir: filepath.Dir(file), SHA256: hex.EncodeToString(sum[:])}
	if err := l.validate(); err != nil {
		return Loaded{}, fmt.Errorf("%w %s: %w", ErrSpec, file, err)
	}
	return l, nil
}

func (l *Loaded) validate() error {
	if l.APIVersion != APIVersion || l.Kind != Kind {
		return fmt.Errorf("want apiVersion %s and kind %s, have %q and %q", APIVersion, Kind, l.APIVersion, l.Kind)
	}
	if n := l.Metadata.Name; len(n) > 63 || !nameRE.MatchString(n) {
		return fmt.Errorf("metadata.name %q must be lowercase letters, digits and dashes", n)
	}
	s := l.Spec
	if r := s.Tests.Runner; r != "" && r != RunnerGo && r != RunnerNode {
		return fmt.Errorf("spec.tests.runner %q: want go or node", r)
	}
	if l.IsNode() && len(s.AllowDependencies) > 0 {
		return errors.New("spec.allowDependencies: a check has the packages that the base names, and no others, so a task whose tests run in Node can't change them")
	}
	if err := checkTitle(s.Title); err != nil {
		return err
	}
	if s.Area != "" && (len(s.Area) > 63 || !nameRE.MatchString(s.Area)) {
		return fmt.Errorf("spec.area %q must be lowercase letters, digits and dashes", s.Area)
	}
	if err := checkField("spec.says", s.Says, MaxSays); err != nil {
		return err
	}
	ids := map[string]bool{}
	for i, c := range s.Brief.DoneWhen {
		if len(c.ID) > 63 || !nameRE.MatchString(c.ID) {
			return fmt.Errorf("spec.brief.doneWhen[%d].id %q must be lowercase letters, digits and dashes", i, c.ID)
		}
		if ids[c.ID] {
			return fmt.Errorf("spec.brief.doneWhen[%d].id %s is used twice", i, c.ID)
		}
		ids[c.ID] = true
		for _, n := range c.Tests {
			if !l.isTestName(n) {
				return fmt.Errorf("spec.brief.doneWhen[%d]: %q is not a test name", i, n)
			}
		}
	}
	if len(s.AllowedPaths) == 0 {
		return errors.New("spec.allowedPaths is empty, so no hand-in could change anything")
	}
	for _, p := range s.AllowedPaths {
		if err := checkPattern(p); err != nil {
			return fmt.Errorf("spec.allowedPaths: %w", err)
		}
	}
	for _, p := range s.ProtectedPaths {
		if err := checkPattern(p); err != nil {
			return fmt.Errorf("spec.protectedPaths: %w", err)
		}
	}
	for i, d := range s.AllowDependencies {
		if err := checkDependency(d); err != nil {
			return fmt.Errorf("spec.allowDependencies[%d]: %w", i, err)
		}
	}
	if s.Tests.Holdout != "" && !hexRE.MatchString(s.Tests.Holdout) {
		return errors.New("spec.tests.holdout must be 64 lowercase hex digits: the sha256 of the holdout's file")
	}
	seen := map[string]bool{}
	for i, f := range s.Tests.Files {
		if err := checkRepoPath(f.Path); err != nil {
			return fmt.Errorf("spec.tests.files[%d].path: %w", i, err)
		}
		if seen[f.Path] {
			return fmt.Errorf("spec.tests.files[%d].path %s is listed twice", i, f.Path)
		}
		seen[f.Path] = true
		if err := checkRepoPath(f.Source); err != nil {
			return fmt.Errorf("spec.tests.files[%d].source: %w", i, err)
		}
		if !hexRE.MatchString(f.SHA256) {
			return fmt.Errorf("spec.tests.files[%d].sha256 must be 64 lowercase hex digits", i)
		}
		if err := f.checkPlace(l.IsNode()); err != nil {
			return fmt.Errorf("spec.tests.files[%d].%w", i, err)
		}
	}
	if len(s.Tests.MustPass) == 0 {
		return errors.New("spec.tests.mustPass is empty, so nothing would have to start passing")
	}
	for i, m := range s.Tests.MustPass {
		if err := checkPackage(m.Package, false); err != nil {
			return fmt.Errorf("spec.tests.mustPass[%d].package: %w", i, err)
		}
		if len(m.Tests) == 0 {
			return fmt.Errorf("spec.tests.mustPass[%d] names no tests", i)
		}
		for _, n := range m.Tests {
			if !l.isTestName(n) {
				return fmt.Errorf("spec.tests.mustPass[%d]: %q is not a test name", i, n)
			}
		}
	}
	if d := s.Demo; d != nil {
		if d.Watch == "" {
			return errors.New("spec.demo.watch is empty: say in a sentence what to look at")
		}
		if err := checkField("spec.demo.watch", d.Watch, MaxSays); err != nil {
			return err
		}
		if !slices.ContainsFunc(s.Tests.MustPass, func(m PackageTests) bool { return m.Package == d.Package && slices.Contains(m.Tests, d.Test) }) {
			return fmt.Errorf("spec.demo: %q in %q isn't one of the tests in spec.tests.mustPass", d.Test, d.Package)
		}
	}
	if err := l.loadStory(); err != nil {
		return err
	}
	for i, p := range s.Tests.KeepPassing {
		if err := checkPackage(p, true); err != nil {
			return fmt.Errorf("spec.tests.keepPassing[%d]: %w", i, err)
		}
	}
	l.Timeout = DefaultTimeout
	if s.Timeout != "" {
		d, err := time.ParseDuration(s.Timeout)
		if err != nil || d <= 0 || d > MaxTimeout {
			return fmt.Errorf("spec.timeout %q must be a duration up to %s", s.Timeout, MaxTimeout)
		}
		l.Timeout = d
	}
	return nil
}

// testPaths are where the spec's tests are, and what they read.
func (l Loaded) testPaths() []string {
	if l.IsNode() {
		return nodeTestPaths
	}
	return testPaths
}

// nodeProtected are the paths that only a spec for Node protects: tests and what helps them,
// and whatever has a say in how they are built and what they load.
func (l Loaded) nodeProtected() []string {
	if !l.IsNode() {
		return nil
	}
	return slices.Concat(nodeTestPaths, nodeHelpers, nodeSteers)
}

func (l Loaded) isTestName(name string) bool {
	if l.IsNode() {
		return isNodeName(name)
	}
	return testRE.MatchString(name)
}

// checkPlace checks what the spec says of the file whose place f takes.
func (f LockedFile) checkPlace(node bool) error {
	switch {
	case f.Replaces != "" && !hexRE.MatchString(f.Replaces):
		return errors.New("replaces must be 64 lowercase hex digits: the sha256 of the file that the repository has there")
	case f.Replaces != "" && f.Replaces == f.SHA256:
		return errors.New("replaces is the file's own hash: leave it out if the file stays as it is")
	case f.Drops == nil:
		return nil
	case f.Replaces == "":
		return errors.New("drops names tests of the file that this one replaces, and there is no replaces")
	case len(f.Drops.Tests) == 0:
		return errors.New("drops names no tests")
	case f.Drops.Why == "":
		return errors.New("drops.why is empty: say in a sentence why they go away")
	}
	for i, n := range f.Drops.Tests {
		if !node && !isTest(n) || node && !isNodeName(n) || slices.Contains(f.Drops.Tests[:i], n) {
			return fmt.Errorf("drops.tests[%d]: %q isn't the name of another whole test", i, n)
		}
	}
	return checkField("drops.why", f.Drops.Why, MaxSays)
}

// Allowed reports whether a hand-in may change path p at all.
func (l Loaded) Allowed(p string) bool {
	for _, pat := range l.Spec.AllowedPaths {
		if Match(pat, p) {
			return true
		}
	}
	return false
}

// Protected reports whether p is a path no hand-in may change.
func (l Loaded) Protected(p string) bool {
	for _, f := range l.Spec.Tests.Files {
		if f.Path == p {
			return true
		}
	}
	for _, pats := range [][]string{DefaultProtected, l.nodeProtected(), l.Spec.ProtectedPaths} {
		for _, pat := range pats {
			if Match(pat, p) {
				return true
			}
		}
	}
	return false
}

// NotTests lists the locked files that are neither tests nor in a testdata
// directory. Every hand-in that passes brings the locked files along, so such
// a one gets into the repository's own programs, its scripts or its CI, and
// somebody has to have read it.
func (l Loaded) NotTests() []string {
	var out []string
	for _, f := range l.Spec.Tests.Files {
		if !slices.ContainsFunc(l.testPaths(), func(pat string) bool { return Match(pat, f.Path) }) {
			out = append(out, f.Path)
		}
	}
	return out
}

// lockedFiles reads every locked test file and checks it against its
// pinned hash.
func (l Loaded) lockedFiles() ([][]byte, []FileDigest, error) {
	var bodies [][]byte
	var digests []FileDigest
	for _, f := range l.Spec.Tests.Files {
		b, err := os.ReadFile(filepath.Join(l.Dir, filepath.FromSlash(f.Source)))
		if err != nil {
			return nil, nil, fmt.Errorf("%w %s: locked test: %w", ErrSpec, l.File, err)
		}
		sum := sha256.Sum256(b)
		if got := hex.EncodeToString(sum[:]); got != f.SHA256 {
			return nil, nil, fmt.Errorf("%w %s: locked test %s has sha256 %s, but the spec pins %s", ErrSpec, l.File, f.Source, got, f.SHA256)
		}
		bodies = append(bodies, b)
		digests = append(digests, FileDigest{Path: f.Path, SHA256: f.SHA256})
	}
	return bodies, digests, nil
}

// checkRepoPath accepts a clean, relative, slash-separated path that stays
// inside its root and out of .git.
func checkRepoPath(p string) error {
	if p == "" || p == "." || strings.HasPrefix(p, "/") || strings.Contains(p, `\`) ||
		path.Clean(p) != p || p == ".." || strings.HasPrefix(p, "../") {
		return fmt.Errorf("%q must be a clean relative path inside the repository", p)
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".git" {
			return fmt.Errorf("%q is inside .git", p)
		}
	}
	return nil
}

// checkPackage accepts ./dir, and with wildcard also ./dir/... and ./... .
func checkPackage(p string, wildcard bool) error {
	if p == "." || (wildcard && p == "./...") {
		return nil
	}
	rest, ok := strings.CutPrefix(p, "./")
	if !ok {
		return fmt.Errorf("%q must start with ./", p)
	}
	if wildcard {
		rest = strings.TrimSuffix(rest, "/...")
	}
	if strings.Contains(rest, "...") {
		return fmt.Errorf("%q: ... may only end a keepPassing pattern", p)
	}
	return checkRepoPath(rest)
}

// checkPattern accepts a relative glob whose ** segments stand alone.
func checkPattern(p string) error {
	if p == "" || strings.HasPrefix(p, "/") || strings.Contains(p, `\`) {
		return fmt.Errorf("%q must be a relative, slash-separated glob", p)
	}
	for _, seg := range strings.Split(p, "/") {
		switch {
		case seg == "**":
		case seg == "" || seg == "." || seg == "..":
			return fmt.Errorf("%q has an empty, . or .. segment", p)
		case strings.Contains(seg, "**"):
			return fmt.Errorf("%q: ** must be a whole segment", p)
		default:
			if _, err := path.Match(seg, ""); err != nil {
				return fmt.Errorf("%q: %w", p, err)
			}
		}
	}
	return nil
}

// Match reports whether a slash-separated path matches pattern, where each
// segment matches as in path.Match and a ** segment matches zero or more
// segments.
func Match(pattern, name string) bool {
	return matchSegs(strings.Split(pattern, "/"), strings.Split(name, "/"))
}

func matchSegs(ps, ns []string) bool {
	for len(ps) > 0 {
		if ps[0] == "**" {
			for len(ps) > 1 && ps[1] == "**" {
				ps = ps[1:]
			}
			if len(ps) == 1 {
				return true
			}
			for i := 0; i <= len(ns); i++ {
				if matchSegs(ps[1:], ns[i:]) {
					return true
				}
			}
			return false
		}
		if len(ns) == 0 {
			return false
		}
		if ok, err := path.Match(ps[0], ns[0]); err != nil || !ok {
			return false
		}
		ps, ns = ps[1:], ns[1:]
	}
	return len(ns) == 0
}
