package problems

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

// A version of a spec that was written against a change (#673). An agent that
// reads a change which passed its task's tests can bring a version that adds to
// those, to show what is wrong with it. A spec check runs that change too, and it
// has to fail the version's tests, or there is nothing wrong with it that they
// show.

// failedGate is the first gate that a hand-in failed, or nil if it passed.
func (v *Verdict) failedGate() *Gate {
	if i := slices.IndexFunc(v.Gates, func(g Gate) bool { return !g.Passed }); i >= 0 {
		return &v.Gates[i]
	}
	return nil
}

// faults are the tests of a hand-in's must-pass gate that ran, or began to, and
// that it didn't pass, each with its package. One that skips, or that the package
// never came to, says nothing about it.
func (v *Verdict) faults() []string {
	var out []string
	for _, t := range v.Tests {
		if t.Result == "fail" || t.Result == "timeout" {
			out = append(out, t.Package+" "+t.Test)
		}
	}
	return out
}

// judgeAgainst says how the change f did that a spec was written against, by the
// verdict on each of its runs, and what blocks the lock of the spec if those show
// nothing wrong with it.
func judgeAgainst(f Fake, runs []*Verdict) (*AgainstCheck, *Finding) {
	out := &AgainstCheck{Handin: f.Name, Patch: runs[0].Patch.SHA256, ChangeID: runs[0].Patch.ChangeID}
	nothing := func(why string) (*AgainstCheck, *Finding) {
		return out, &Finding{Kind: FindShowsNothing, Blocks: true, Subject: f.Name,
			Detail: fmt.Sprintf("The change that this version was written against, hand-in %s, %s. So its tests show nothing wrong with it.", f.Name, why),
			Fix:    "Bring a test that runs with the change and fails each time, because of what the change does."}
	}
	var gates []*Gate
	for _, v := range runs {
		if g := v.failedGate(); g != nil {
			gates = append(gates, g)
		}
	}
	if len(gates) == 0 {
		return nothing("passes its tests")
	}
	g := gates[0]
	out.Gate, out.Detail = g.Name, g.Detail
	if len(gates) < len(runs) {
		return nothing(fmt.Sprintf("passed its tests one time, and failed the %s gate another: %s", g.Name, g.Detail))
	}
	if slices.ContainsFunc(gates, func(x *Gate) bool { return x.Name != g.Name }) {
		return nothing("doesn't fail the same tests each time")
	}
	switch g.Name {
	case GateMustPass:
		if unbuilt(runs[0].Tests) {
			return nothing("doesn't build with its tests: " + g.Detail)
		}
		each := runs[0].faults()
		for _, v := range runs[1:] {
			each = slices.DeleteFunc(each, func(t string) bool { return !slices.Contains(v.faults(), t) })
		}
		if len(each) == 0 {
			return nothing("fails none of its tests each time: " + g.Detail)
		}
		for _, t := range each {
			pkg, name, _ := strings.Cut(t, " ")
			if n := len(out.Tests); n > 0 && out.Tests[n-1].Package == pkg {
				out.Tests[n-1].Tests = append(out.Tests[n-1].Tests, name)
			} else {
				out.Tests = append(out.Tests, PackageTests{Package: pkg, Tests: []string{name}})
			}
		}
	case GateKeepPassing:
		// It passed this gate with the version before, so whatever fails now came
		// with this one.
		if slices.ContainsFunc(gates, func(x *Gate) bool { return x.Detail != g.Detail }) {
			return nothing("doesn't fail the same tests each time")
		}
	case GateRerun:
		return nothing("passes its tests one time, and fails them another: " + g.Detail)
	default:
		return nothing(fmt.Sprintf("was refused by the %s gate before any of its tests ran: %s", g.Name, g.Detail))
	}
	out.Fails = true
	return out, nil
}

// takesPlace lists the locked files of a spec whose place something else has at
// commit. With a hand-in, whatever tests that one has go away.
func (c Checker) takesPlace(ctx context.Context, repo, commit string, spec Loaded) ([]string, error) {
	locked, _, err := spec.lockedFiles()
	if err != nil {
		return nil, err
	}
	var out []string
	for i, p := range spec.lockedPaths() {
		entry, err := c.git(ctx, repo, nil, "ls-tree", "-z", "--full-tree", commit, "--", p)
		if err != nil {
			return nil, err
		}
		if len(entry) == 0 {
			continue
		}
		blob, err := c.git(ctx, repo, locked[i], "hash-object", "--stdin")
		if err != nil {
			return nil, err
		}
		// A mode, a type and an object, then a tab and the path.
		meta, _, _ := strings.Cut(string(entry), "\t")
		if f := strings.Fields(meta); len(f) != 3 || f[2] != strings.TrimSpace(string(blob)) {
			out = append(out, p)
		}
	}
	return out, nil
}
