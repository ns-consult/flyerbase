package problems

import (
	"slices"
	"strings"
	"time"
)

// Gate names, in the order a check runs them.
const (
	GateApply        = "apply"
	GateScope        = "scope"
	GateDependencies = "dependencies"
	GateMustPass     = "must-pass"
	GateKeepPassing  = "keep-passing"
	GateRerun        = "rerun"
	GateHoldout      = "holdout"
)

// Verdict is the outcome of checking one hand-in against one task. It
// names everything the check depended on by hash, so anyone can run it
// again and get the same answer.
type Verdict struct {
	Task    string `json:"task"`
	Problem string `json:"problem,omitempty"`
	// Passed is true only when every gate passed.
	Passed bool `json:"passed"`
	// Base is the commit checked against; Head is the commit the hand-in
	// came from, when it was a branch.
	Base string `json:"base"`
	Head string `json:"head,omitempty"`
	// Patch is the hand-in itself.
	Patch PatchDigest `json:"patch"`
	// Spec is the task spec and its locked tests.
	Spec SpecDigest `json:"spec"`
	// Gates are the gates that ran, in order. A gate that fails stops the
	// ones after it, except that both test gates come from one run.
	Gates []Gate `json:"gates"`
	// Tests are the results of the tests that must pass.
	Tests []TestResult `json:"tests,omitempty"`
	// Demo is what the spec's demo printed with the hand-in, if the spec has one.
	Demo *Shown `json:"demo,omitempty"`
	// Skipped are the tests that skipped the first time, a skipped subtest as
	// TestName/subtest. They say nothing about the hand-in.
	Skipped []PackageTests `json:"skipped,omitempty"`
	// Rerun are the tests that failed the rerun gate: they passed, and didn't
	// when they ran a second time, or they skip only with the hand-in.
	Rerun []TestResult `json:"rerun,omitempty"`
	// ReadFirst are the places in the hand-in's new code that a reviewer reads
	// first, at most 100 of them. Only a hand-in that passed its tests has any.
	ReadFirst []Place `json:"readFirst,omitempty"`
	// Coverage is how much of the hand-in's new code the tests run, once every
	// gate passed. Without it, nobody found out.
	Coverage *Coverage `json:"coverage,omitempty"`
	// FailedPackages failed for some reason other than a must-pass test.
	FailedPackages []string `json:"failedPackages,omitempty"`
	// Others are tests besides the must-pass ones that failed, with what they printed: one of
	// each package at least, and maxOthers in all if that takes no more. In a verdict that
	// passed, they failed once and passed when they ran again (SecondLook).
	Others []TestResult `json:"others,omitempty"`
	// Unfinished is true when the check never got to its end, because of what the
	// hand-in does to the machine that it runs on. The gate that failed says what,
	// and no test has a say.
	Unfinished bool `json:"unfinished,omitempty"`
	// Holdout is the spec's pinned holdout, when it pins one: whether the
	// check ran its hidden tests and whether they passed. Which tests ran
	// and what they printed are only in HoldoutReport.
	Holdout  *HoldoutDigest `json:"holdout,omitempty"`
	Runner   Runner         `json:"runner"`
	Started  time.Time      `json:"started"`
	Finished time.Time      `json:"finished"`

	hidden *HoldoutReport
}

// PatchDigest identifies a hand-in and lists what it changes.
type PatchDigest struct {
	SHA256 string `json:"sha256"`
	// ChangeID identifies what the hand-in changes, once it applied: two
	// patches that make the same change have the same one, however each was
	// written.
	ChangeID string   `json:"changeId,omitempty"`
	Changed  []Change `json:"changed,omitempty"`
}

// Change is one path a hand-in changes.
type Change struct {
	Path string `json:"path"`
	// Status is A (added), M (modified), D (deleted) or T (type changed).
	Status string `json:"status"`
	// Mode is the file's git mode after the change: empty when the change
	// deletes it.
	Mode string `json:"mode,omitempty"`

	oldMode string
}

// SpecDigest identifies the spec and the locked tests a check used.
type SpecDigest struct {
	SHA256 string       `json:"sha256"`
	Tests  []FileDigest `json:"tests,omitempty"`
}

// FileDigest is a locked test file's destination and pinned hash.
type FileDigest struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
}

// Gate is one gate's outcome.
type Gate struct {
	Name   string `json:"name"`
	Passed bool   `json:"passed"`
	Detail string `json:"detail,omitempty"`
}

// TestResult is one test's result: pass, fail, skip, missing (no result was
// reported), timeout or build-failed. In the rerun gate it can also be
// forged, when the checker made the test fail and it reported something else,
// or newly-skipped, when it skips with the hand-in and runs without it.
type TestResult struct {
	Package string  `json:"package"`
	Test    string  `json:"test"`
	Result  string  `json:"result"`
	Elapsed float64 `json:"elapsed,omitempty"`
	// Output is the test's own output, trimmed, when it didn't pass.
	Output string `json:"output,omitempty"`
	// BuildError is go's first error when its package didn't build.
	BuildError string `json:"buildError,omitempty"`

	crash string // why its test binary crashed, if it says so
}

// Runner says where and with what a check ran.
type Runner struct {
	// Kind is local, ci or sandbox.
	Kind string `json:"kind"`
	// Go is the toolchain version that ran the tests.
	Go string `json:"go,omitempty"`
	// Node is the version of Node, where that ran them.
	Node string `json:"node,omitempty"`
	// Image is the spec's pinned image; a local run doesn't use it.
	Image string `json:"image,omitempty"`
}

// Unfinished returns the verdict on a hand-in, or on a fake, that a check of the kind
// runner never gets to the end of. why says what it does to the machine that it runs on, as
// in "it ended the machine that its tests ran on", and is the detail of the must-pass gate.
func Unfinished(spec Loaded, r Resolved, runner, why string) (*Verdict, error) {
	_, digests, err := spec.lockedFiles()
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	v := &Verdict{
		Task: spec.Metadata.Name, Problem: spec.Spec.Problem, Base: r.Base, Head: r.Head,
		Patch: PatchDigest{SHA256: patchSHA(r.Patch)}, Spec: SpecDigest{SHA256: spec.SHA256, Tests: digests},
		Runner: Runner{Kind: runner, Image: spec.Spec.Tests.Image}, Started: now, Finished: now, Unfinished: true,
	}
	if pin := spec.Spec.Tests.Holdout; pin != "" {
		v.Holdout = &HoldoutDigest{SHA256: pin}
	}
	v.add(Gate{Name: GateMustPass, Detail: why})
	return v, nil
}

// maxOthers is how many failed tests besides the must-pass ones a verdict has, with what
// each printed. The gate's detail names all of them.
const maxOthers = 5

// OthersFailed reports whether tests besides the must-pass ones are all that a hand-in
// failed. Such a test isn't about the task, and may have failed by luck, as on a machine that
// stalls. So whoever runs the check has all of them run once more, and gives both verdicts to
// SecondLook.
func (v *Verdict) OthersFailed() bool {
	g := v.failedGate()
	return g != nil && g.Name == GateKeepPassing && len(v.Others) > 0 && !slices.ContainsFunc(v.FailedPackages, func(pkg string) bool {
		return !slices.ContainsFunc(v.Others, func(t TestResult) bool { return t.Package == pkg })
	})
}

// SecondLook is the verdict on a hand-in from a second run of the gates, after only tests
// besides the must-pass ones had failed in first. If it passed now, it says which did.
func (v *Verdict) SecondLook(first *Verdict) {
	if v.Passed {
		v.byLuck(GateKeepPassing, first.Others)
	}
}

// byLuck adds tests that failed once and passed when they ran again, and has the gate that
// they failed say so.
func (v *Verdict) byLuck(gate string, tests []TestResult) {
	var names []string
	for _, t := range tests {
		if top, _, sub := strings.Cut(t.Test, "/"); !sub || !slices.Contains(names, t.Package+" "+top) {
			names = append(names, t.Package+" "+t.Test)
		}
	}
	for i := range v.Gates {
		if v.Gates[i].Name == gate {
			v.Gates[i].Detail = "failed in a first run, and passed in the next: " + listSome(names, maxNoted)
		}
	}
	v.Others = append(v.Others, tests...)
}

// has reports whether the verdict has a gate, passed or not.
func (v *Verdict) has(gate string) bool {
	return slices.ContainsFunc(v.Gates, func(g Gate) bool { return g.Name == gate })
}

// MustsOnly reports whether a fake got past the must-pass tests and no other test ran on it
// (Input.MustsOnly).
func (v *Verdict) MustsOnly() bool { return v.Passed && !v.has(GateKeepPassing) }

func (v *Verdict) add(g Gate) {
	v.Gates = append(v.Gates, g)
	v.Passed = true
	for _, g := range v.Gates {
		if !g.Passed {
			v.Passed = false
		}
	}
}
