package checker

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ns-consult/flyerbase/internal/problems"
)

// CheckPath is the check executor's endpoint: POST a check as a tar
// stream, and get back a verdict, or a hidden run's report, as JSON.
const CheckPath = "/v1/check"

// The phases of a check in the sandbox, each in a pod of its own.
const (
	// PhaseGates runs every gate up to the tests as they are.
	PhaseGates = "gates"
	// PhaseRerun runs the tests a second time, in a fresh pod: nothing that the
	// hand-in's code did in the first one, or left running there, has a say in
	// this run. It counts only for a hand-in that passed the gates.
	PhaseRerun = "rerun"
	// PhaseHoldout runs only the hidden tests, in a fresh pod, for a
	// hand-in that passed the other gates. No other phase's pod gets them.
	PhaseHoldout = "holdout"
	// PhaseCoverage runs the tests once more, in a fresh pod, to say how much of
	// a hand-in's new code they run. It decides nothing, and nobody asks about one
	// that didn't pass every gate.
	PhaseCoverage = "coverage"
	// PhaseBuild compiles what a spec's tests need on its base, for the pods
	// of a spec check to start off with, and of the checks after it. It runs none of
	// that, neither the repository's code nor the spec's, so nothing but go had a
	// hand in what it answers with: the entries of its build cache that aren't the
	// image's, as a tar stream.
	PhaseBuild = "build"
	// PhaseSpec runs a spec's tests on its base before the spec is
	// locked, with no hand-in: the first step of a spec check.
	PhaseSpec = "spec"
	// PhaseFake runs every gate on a fake (problems.Input.Fake). The must-pass
	// tests come first there, so what a fake leaves behind in its pod can't make
	// it look as if they caught it, and its second run needs no fresh one.
	PhaseFake = "fake"
)

// The entries of a check's tar stream. The spec's files go under spec/,
// and in the holdout phase the holdout's under holdout/. The build and the
// spec phase have no hand-in.patch. What a build phase compiled goes under
// cache/, last.
const (
	entryJob   = "job.json"
	entryPack  = "base.pack"
	entryPatch = "hand-in.patch"
	dirSpec    = "spec"
	dirHoldout = "holdout"
	dirCache   = "cache"
)

// request is job.json.
type request struct {
	Phase string `json:"phase"`
	// Base is the commit base.pack holds, which the hand-in is checked
	// against.
	Base string `json:"base"`
	// Spec and Holdout are the files of the spec and the holdout, under
	// spec/ and holdout/.
	Spec      string   `json:"spec"`
	Holdout   string   `json:"holdout,omitempty"`
	Protected []string `json:"protected,omitempty"`
	// PullRequest has the gates phase refuse a hand-in that leaves out the
	// locked tests. A fake may.
	PullRequest bool `json:"pullRequest,omitempty"`
	// RerunApart has the gates phase leave the second run to a rerun phase.
	// It is set on every such request, so that an executor from before there
	// was one refuses it.
	RerunApart bool `json:"rerunApart,omitempty"`
	// Skipped are the tests that skipped in the gates phase, or do as a rule, for
	// the rerun phase to run without the hand-in first.
	Skipped []problems.PackageTests `json:"skipped,omitempty"`
	// SkipAnyway are tests that skipped on the base in the spec phase, so that the
	// fake phase doesn't have to run those again. The rerun phase takes them too.
	SkipAnyway []problems.PackageTests `json:"skipAnyway,omitempty"`
	// MustsOnly has the fake phase stop after the must-pass tests.
	MustsOnly bool `json:"mustsOnly,omitempty"`
	// Runs is how many times the spec phase runs the tests on the base, and Others what
	// the ones besides the spec's own do in those runs.
	Runs   int                 `json:"runs,omitempty"`
	Others problems.OtherTests `json:"others,omitempty"`
}

// response is what a check executor answers.
type response struct {
	Verdict *problems.Verdict       `json:"verdict,omitempty"`
	Rerun   *problems.RerunReport   `json:"rerun,omitempty"`
	Report  *problems.HoldoutReport `json:"report,omitempty"`
	// Coverage is the coverage phase's.
	Coverage *problems.CoverageReport `json:"coverage,omitempty"`
	// Card is the spec phase's: the runs on the base, not yet finished. Skips are
	// the tests that skipped in all of them.
	Card  *problems.Card          `json:"card,omitempty"`
	Skips []problems.PackageTests `json:"skips,omitempty"`
	Error string                  `json:"error,omitempty"`
	// Kind is the kind of error, so the checker can treat it as Local's:
	// kindSpec, kindHoldout or kindEnvironment, or none for any other.
	Kind string `json:"kind,omitempty"`
}

const (
	kindSpec        = "spec"
	kindHoldout     = "holdout"
	kindEnvironment = "environment"
)

// checkAllowance is how long a pod may take on top of the spec's timeout:
// go test's build allowance, the checkout and the load of the base.
const checkAllowance = 15 * time.Minute

// Pods hands out fresh check executors: sandbox.Claims claims a pod from
// a warm pool for each.
type Pods interface {
	// Claim returns the base URL of a fresh executor, and release, which
	// gives it back. If release never runs, the executor goes at lifetime.
	Claim(ctx context.Context, lifetime time.Duration) (url string, release func(), err error)
}

// Sandbox runs each check in sandbox pods, where the hand-in's code has no
// network and no credentials, and a pod serves one check and is
// discarded. Each pod gets the base commit as a pack of its tree with no
// history, the hand-in as a patch, and the spec with its locked tests, and
// nothing else of the repository or the checker. The gates run in one pod.
// The second run of a hand-in's tests has another, fresh one, and only a
// hand-in that passed that too gets a third for the hidden tests. So its
// code never runs where it could have prepared anything, nor where the
// hidden tests are until they are what it is tested with. One more pod finds
// out how much of the new code of one that passed the tests run. If there may be
// several pods at work, that one and the second run begin beside the gates.
//
// A spec check needs a pod for each fake, all on the same base. So one compiles
// that first, and the others start off with what came of it. So do the pods of the
// checks after that, a hand-in's too, until another base was compiled.
type Sandbox struct {
	Pods Pods
	// HTTP calls the executors; nil means a client that ignores any proxy,
	// since the pods are on the cluster's own network.
	HTTP *http.Client
	// Git is the git binary that packs the base: "git" by default.
	Git string
	// Dir is where what the pods start off with is kept, a few hundred MB:
	// os.TempDir() by default.
	Dir string
	// AtOnce is how many pods may be at work at the same time, for all checks together:
	// 1 by default.
	AtOnce int

	kept  kept
	packs packs
	usual usual
	// places are those of the pods at work, and builds that of the one that compiles a
	// base: what comes of that may be all that the next check needs.
	places, builds line
	// handins and specs count those that began, for their turns.
	handins, specs atomic.Int64
}

// The turns of what waits for a pod (line). The build that a check begins with goes first,
// since others may wait for it as well. Behind it come the hand-ins, and behind all of
// those the spec checks.
const (
	first      = 0
	specChecks = 1 << 40
)

// nextHandin is the turn of a hand-in that begins now, for all of its runs. Those of one that
// began before go first: a verdict needs all of them, so two hand-ins that took turns would
// both be through as late as the last one.
func (s *Sandbox) nextHandin() int64 { return first + s.handins.Add(1) }

// turnOf is a spec check's turn for its run on the base, behind all that began before it: of
// two at the same time the first is hardly slower than alone, and the other one gets the
// places that it leaves. Its fakes have the turn after that, as the run on the base takes
// longest. The check of tests that an agent brought against a change goes with the hand-ins.
func (s *Sandbox) turnOf(j SpecJob) int64 {
	if j.Against != nil {
		return s.nextHandin()
	}
	return specChecks + 2*s.specs.Add(1)
}

// together is how many of a spec check's runs begin at the same time: if there may be
// several pods, all of them do, and then wait for their places (send). If only as many did
// as there are places, the next check would get each one that is over before this one asks
// for it again.
func (s *Sandbox) together(runs int) int {
	if s.AtOnce > 1 {
		return runs
	}
	return 1
}

// Run implements Runner.
func (s *Sandbox) Run(ctx context.Context, j Job) (Result, error) {
	r, err := problems.Checker{Git: s.Git}.Resolve(ctx, problems.Input{Spec: j.Spec, Repo: j.Repo, Base: j.Base, Head: j.Head})
	if err != nil {
		return Result{}, err
	}
	pack, err := s.packs.of(ctx, firstOf(s.Git, "git"), j.Repo, r.Base)
	if err != nil {
		return Result{}, err
	}
	files, specFile, err := filesOf(dirSpec, j.Spec.File, j.Spec.Dir, lockedSources(j.Spec.Spec.Tests.Files))
	if err != nil {
		return Result{}, fmt.Errorf("spec: %w", err)
	}
	b := specBase{commit: r.Base, pack: pack, files: files, spec: specFile, turn: s.nextHandin()}
	if !j.Spec.IsNode() {
		var done func()
		b.built, done = s.kept.take()
		defer done()
	}
	req := request{Protected: j.Protected, PullRequest: true}
	beside := s.besideGates(ctx, j.Spec, &b, r.Patch, req)
	defer beside.stop() // before done takes back what their pods start off with
	v, err := s.gates(ctx, j.Spec, b, r.Patch, req)
	if err != nil {
		return Result{}, err
	}
	if v.OthersFailed() {
		first := v
		slog.InfoContext(ctx, "run all tests of a hand-in once more", "task", v.Task, "failed", v.Others[0].Package+" "+v.Others[0].Test, "of", len(v.Others))
		if v, err = s.gates(ctx, j.Spec, b, r.Patch, req); err != nil {
			return Result{}, err
		}
		v.SecondLook(first)
	}
	v.Head = r.Head
	if v.Passed {
		if err := s.rerun(ctx, j.Spec, b, r.Patch, req, v, beside); err != nil {
			return Result{}, err
		}
	}
	if v.Passed {
		s.usual.are(j.Spec, v.Skipped, true)
	}
	out := Result{Verdict: v}
	if j.Holdout != nil && v.Passed {
		if err := s.holdout(ctx, j, b, r.Patch, v); err != nil {
			return Result{}, err
		}
		out.Hidden = v.HoldoutReport()
	}
	if v.Passed {
		covered := func() (*problems.CoverageReport, error) { return s.coverage(ctx, j.Spec, b, r.Patch) }
		if beside.covered != nil {
			covered = beside.covered.wait
		}
		report, err := covered()
		if err == nil {
			err = v.AddCoverage(report, r.Patch)
		}
		if err != nil { // the verdict stands without it
			slog.WarnContext(ctx, "how much of the new code the tests run", "task", v.Task, "err", err)
		}
	}
	return out, nil
}

// holdout runs the hidden tests in a pod of their own, the only one that gets
// them, and adds what they found to the verdict.
func (s *Sandbox) holdout(ctx context.Context, j Job, b specBase, patch []byte, v *problems.Verdict) error {
	files, holdoutFile, err := filesOf(dirHoldout, j.Holdout.File, j.Holdout.Dir, lockedSources(j.Holdout.Spec.Files))
	if err != nil {
		return &problems.HoldoutError{Err: fmt.Errorf("%w: holdout: %w", problems.ErrSpec, err)}
	}
	maps.Copy(files, b.files)
	hidden := b
	hidden.files = files
	req := request{Phase: PhaseHoldout, Base: b.commit, Spec: b.spec, Holdout: holdoutFile, Protected: j.Protected}
	res, err := again(ctx, func() (response, error) {
		return s.call(ctx, j.Spec.Timeout, req, hidden, patch)
	})
	if err != nil {
		why, err := s.blame(ctx, j.Spec, b, err)
		if err != nil {
			return err
		}
		res.Report = &problems.HoldoutReport{
			Task: v.Task, Problem: v.Problem, Holdout: v.Holdout.SHA256, Spec: v.Spec.SHA256, Patch: v.Patch.SHA256, Base: v.Base, Detail: why,
		}
	}
	if err := v.AddHoldout(res.Report); err != nil {
		return fmt.Errorf("the hidden run's report: %w", err)
	}
	return nil
}

// coverage runs the tests of a hand-in that passed once more, in a pod of
// their own, and says how much of its new code they run.
func (s *Sandbox) coverage(ctx context.Context, spec problems.Loaded, b specBase, patch []byte) (*problems.CoverageReport, error) {
	res, err := s.call(ctx, spec.Timeout, request{Phase: PhaseCoverage, Base: b.commit, Spec: b.spec}, b, patch)
	return res.Coverage, err
}

// gates runs every gate on a hand-in in one pod, but for the second run of
// its tests and the holdout. req says what is particular to this hand-in.
func (s *Sandbox) gates(ctx context.Context, spec problems.Loaded, b specBase, patch []byte, req request) (*problems.Verdict, error) {
	req.Phase, req.Base, req.Spec, req.RerunApart = PhaseGates, b.commit, b.spec, true
	r := problems.Resolved{Base: b.commit, Patch: patch}
	res, err := again(ctx, func() (response, error) {
		// The must-pass tests run by themselves, and then with all others.
		return s.call(ctx, 2*spec.Timeout, req, b, patch)
	})
	if err != nil {
		why, err := s.blame(ctx, spec, b, err)
		if err != nil {
			return nil, err
		}
		return problems.Unfinished(spec, r, "sandbox", why)
	}
	if err := matches(res.Verdict, spec, r); err != nil {
		return nil, err
	}
	return res.Verdict, nil
}

// rerun runs the tests of a hand-in that passed the gates a second time, in a
// fresh pod, and adds what came of that to its verdict. That may have begun beside the
// gates. If only tests besides the must-pass ones fail there, they get another run, as
// in the gates.
func (s *Sandbox) rerun(ctx context.Context, spec problems.Loaded, b specBase, patch []byte, req request, v *problems.Verdict, beside besideGates) (err error) {
	report, counts := beside.report(ctx, v.Skipped)
	if !counts {
		if report, err = s.rerunOnce(ctx, spec, b, patch, req, v); err != nil {
			return err
		}
	}
	if !report.OthersFailed(spec) {
		err = v.AddRerun(report)
	} else {
		slog.InfoContext(ctx, "run all tests of a hand-in once more", "task", v.Task, "failed", report.Tests[0].Package+" "+report.Tests[0].Test, "of", len(report.Tests))
		var again *problems.RerunReport
		if again, err = s.rerunOnce(ctx, spec, b, patch, req, v); err != nil {
			return err
		}
		err = v.AddRerunAgain(report, again)
	}
	if err != nil {
		return fmt.Errorf("the second run's report: %w", err)
	}
	return nil
}

// rerunOnce is one such run, and what came of it.
func (s *Sandbox) rerunOnce(ctx context.Context, spec problems.Loaded, b specBase, patch []byte, req request, v *problems.Verdict) (*problems.RerunReport, error) {
	res, err := s.secondRun(ctx, spec, b, patch, req, v.Skipped)
	if err != nil {
		why, err := s.blame(ctx, spec, b, err)
		if err != nil {
			return nil, err
		}
		v.Unfinished = true
		res.Rerun = &problems.RerunReport{Task: v.Task, Problem: v.Problem, Spec: v.Spec.SHA256, Patch: v.Patch.SHA256, Base: v.Base, Detail: why}
	}
	return res.Rerun, nil
}

// secondRun has a pod run the tests of a hand-in a second time. skipped are the tests that
// may skip.
func (s *Sandbox) secondRun(ctx context.Context, spec problems.Loaded, b specBase, patch []byte, req request, skipped []problems.PackageTests) (response, error) {
	req.Phase, req.Base, req.Spec, req.PullRequest, req.Skipped = PhaseRerun, b.commit, b.spec, false, skipped
	timeout := spec.Timeout
	if len(skipped) > 0 {
		timeout *= 2 // those run on the base before
	}
	return again(ctx, func() (response, error) { return s.call(ctx, timeout, req, b, patch) })
}

// fake runs every gate on a fake, in one pod, or with mustsOnly those before the tests
// and the must-pass tests. What that pod can't get to the end of says nothing about the
// tests, so a fake that ends each has a verdict that says so. The base's tests ran in such
// a pod as well, or there is no lock card.
func (s *Sandbox) fake(ctx context.Context, spec problems.Loaded, b specBase, patch []byte, mustsOnly bool) (*problems.Verdict, error) {
	r := problems.Resolved{Base: b.commit, Patch: patch}
	timeout := 3 * spec.Timeout // the must-pass tests run, then all tests, and then some of them on the base
	if mustsOnly {
		timeout = spec.Timeout
	}
	res, err := again(ctx, func() (response, error) {
		return s.call(ctx, timeout, request{Phase: PhaseFake, Base: b.commit, Spec: b.spec, MustsOnly: mustsOnly}, b, patch)
	})
	var gone *goneError
	if errors.As(err, &gone) {
		return problems.Unfinished(spec, r, "sandbox", gone.why())
	}
	if err != nil {
		return nil, err
	}
	if err := matches(res.Verdict, spec, r); err != nil {
		return nil, err
	}
	if res.Verdict.MustsOnly() && !mustsOnly {
		return nil, errors.New("the check executor's verdict lacks the tests besides the must-pass ones")
	}
	return res.Verdict, nil
}

// oneIsEnough lets the fakes of a spec check see whether one of them got past all tests, for
// a spec that goes back to its writer then (SpecJob.OneIsEnough). A nil one has each of them
// meet all tests.
type oneIsEnough struct {
	all sync.Mutex // held by the one that meets all tests
	got atomic.Bool
}

func (j SpecJob) one() *oneIsEnough {
	if !j.OneIsEnough {
		return nil
	}
	return &oneIsEnough{}
}

// try has run check a fake with the must-pass tests only, and with all tests if those don't
// catch it and none got past all of them so far. One at a time does that. The first one
// begins with it, since most often there is one, and that takes longest.
func (o *oneIsEnough) try(fk problems.Fake, run func(mustsOnly bool) (*problems.Verdict, error)) (*problems.Verdict, error) {
	if o == nil {
		return run(false)
	}
	past := func(v *problems.Verdict) bool { _, f := fk.Judge(v); return f != nil && f.Blocks }
	meetAll := func() (*problems.Verdict, error) {
		v, err := run(false)
		if err == nil && past(v) {
			o.got.Store(true)
		}
		return v, err
	}
	if o.all.TryLock() {
		if !o.got.Load() {
			defer o.all.Unlock()
			return meetAll()
		}
		o.all.Unlock()
	}
	v, err := run(true)
	if err != nil || !past(v) {
		return v, err
	}
	o.all.Lock()
	defer o.all.Unlock()
	if o.got.Load() {
		return v, nil
	}
	return meetAll()
}

// matches checks that the executor's verdict is for this hand-in, spec and
// base, from the sandbox, and hasn't run the holdout: whatever runs in the
// pod is the hand-in's, so the verdict is only as good as these checks.
func matches(v *problems.Verdict, spec problems.Loaded, r problems.Resolved) error {
	pin := spec.Spec.Tests.Holdout
	switch {
	case v == nil:
		return errors.New("the check executor returned no verdict")
	case v.Task != spec.Metadata.Name || v.Problem != spec.Spec.Problem || v.Spec.SHA256 != spec.SHA256:
		return fmt.Errorf("the check executor's verdict is for problem %s task %s spec %.12s", v.Problem, v.Task, v.Spec.SHA256)
	case v.Base != r.Base || v.Patch.SHA256 != sha(string(r.Patch)):
		return fmt.Errorf("the check executor's verdict is for base %.12s and patch %.12s", v.Base, v.Patch.SHA256)
	case v.Runner.Kind != "sandbox":
		return fmt.Errorf("the check executor's verdict is from runner %q", v.Runner.Kind)
	case pin == "" && v.Holdout != nil, pin != "" && (v.Holdout == nil || v.Holdout.SHA256 != pin || v.Holdout.Ran):
		return errors.New("the check executor's verdict doesn't say the spec's holdout is still to run")
	case spec.Spec.Demo == nil && v.Demo != nil:
		return errors.New("the check executor's verdict shows a demo, and the spec has none")
	}
	return nil
}

// SpecCheck implements SpecRunner. The spec's tests run on the base in a
// pod of their own, and each fake goes through the gates in another, so a
// fake's code can change only its own verdict: one attack can't hide what
// another found. The card is finished here, outside the pods, with what
// needs no code to run (problems.Checker.FinishCard): the risk, the fakes'
// checks and the lock assistants. The holdout never goes to a spec
// check's pods.
func (s *Sandbox) SpecCheck(ctx context.Context, j SpecJob) (*problems.Card, error) {
	in := problems.SpecInput{Spec: j.Spec, Repo: j.Repo, Base: j.Base, Fakes: j.Fakes, Attacks: j.Attacks, Against: j.Against, Runs: j.Runs, Runner: "sandbox"}
	fakes, err := in.FakesToRun()
	if err != nil {
		return nil, err
	}
	runs, err := in.RunCount()
	if err != nil {
		return nil, err
	}
	b, err := s.specBase(ctx, j)
	if err != nil {
		return nil, err
	}
	var done atomic.Int32
	tell := func() {
		if j.Step != nil {
			j.Step(1+int(done.Load()), 1+len(fakes))
		}
	}
	tell()
	var through func()
	b.built, through = s.build(ctx, j.Spec, b, len(fakes))
	defer through()
	b.skips = &skips{}
	// One that goes back to its writer whatever else its card says has no use for the
	// packages' other tests, which take the longest.
	others := s.usual.others(j.Spec)
	in.Others = others
	one := j.one()
	if one != nil && len(fakes) > 0 {
		in.Others = problems.OthersNever
	}
	var card *problems.Card
	base := func(ctx context.Context) error {
		// The tests run once more, made to fail, and again so if only one that isn't the
		// spec's went wrong then. All of that can come twice: packages that don't build with
		// the locked tests run without them too.
		res, err := s.call(ctx, 2*time.Duration(runs+2)*j.Spec.Timeout, request{Phase: PhaseSpec, Base: b.commit, Spec: b.spec, Runs: runs, Others: in.Others}, b, nil)
		if err != nil {
			return err
		}
		if card = res.Card; in.Others != problems.OthersNever {
			s.usual.are(j.Spec, res.Skips, in.Others == problems.OthersTwice && steady(card))
		}
		return nil
	}
	after := b
	after.turn++
	tries, verdicts := s.tries(j, after, fakes, one)
	between := func() {
		if j.Between != nil && j.Between() {
			tell()
		}
	}
	all := append([]func(context.Context) error{base}, tries...)
	for i, run := range all {
		all[i] = func(ctx context.Context) error {
			between()
			return run(ctx)
		}
	}
	if err := each(ctx, s.together(len(all)), all, func(n int) { done.Store(int32(n)); tell() }); err != nil {
		return nil, err
	}
	if in.Others == problems.OthersNever && !one.got.Load() {
		// It doesn't go back after all, and may be locked by what its card says.
		in.Others = others
		between()
		if err := base(ctx); err != nil {
			return nil, err
		}
	}
	return problems.Checker{Git: s.Git}.FinishCard(ctx, in, card, verdicts)
}

// steady says that nothing on a spec's card is wrong with how its tests came out on the base
// each time, and with each made to fail.
func steady(card *problems.Card) bool {
	return !slices.ContainsFunc(card.Findings, func(f problems.Finding) bool {
		return f.Kind == problems.FindRerunDiffers || f.Kind == problems.FindFlaky || f.Kind == problems.FindBaseFails
	})
}

// TryFakes implements FakeRunner: each fake goes through the gates in a
// pod of its own, as in SpecCheck.
func (s *Sandbox) TryFakes(ctx context.Context, j SpecJob) ([]*problems.Verdict, error) {
	fakes, err := problems.SpecInput{Spec: j.Spec, Fakes: j.Fakes, Attacks: j.Attacks}.FakesToRun()
	if err != nil {
		return nil, err
	}
	b, err := s.specBase(ctx, j)
	if err != nil {
		return nil, err
	}
	var through func()
	b.built, through = s.build(ctx, j.Spec, b, len(fakes))
	defer through()
	tries, verdicts := s.tries(j, b, fakes, j.one())
	if err := each(ctx, s.together(len(tries)), tries, func(int) {}); err != nil {
		return nil, err
	}
	return verdicts, nil
}

// specBase is what every pod of a spec check gets: the base commit, packed,
// and the spec with its locked tests, with the name of the spec's file
// among them. It may also start off with what a pod before compiled, and with
// which tests skip on the base. turn is which of the pods that wait for a place
// goes first (line), and placed is called once one has its place.
type specBase struct {
	commit string
	pack   []byte
	files  map[string][]byte
	spec   string
	built  *compiled
	skips  *skips
	turn   int64
	placed func()
}

// skips are the tests that skip on the base, once the pod that ran them there has said so
// (call), for the fakes' pods that begin after that (send). A nil one knows of none.
type skips struct {
	mu    sync.Mutex
	tests []problems.PackageTests
}

func (s *skips) are(tests []problems.PackageTests) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tests = tests
}

func (s *skips) known() []problems.PackageTests {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tests
}

func (s *Sandbox) specBase(ctx context.Context, j SpecJob) (specBase, error) {
	r, err := problems.Checker{Git: s.Git}.Resolve(ctx, problems.Input{Spec: j.Spec, Repo: j.Repo, Base: j.Base})
	if err != nil {
		return specBase{}, err
	}
	b := specBase{commit: r.Base, turn: s.turnOf(j)}
	if b.pack, err = s.packs.of(ctx, firstOf(s.Git, "git"), j.Repo, r.Base); err != nil {
		return specBase{}, err
	}
	if b.files, b.spec, err = filesOf(dirSpec, j.Spec.File, j.Spec.Dir, lockedSources(j.Spec.Spec.Tests.Files)); err != nil {
		return specBase{}, fmt.Errorf("spec: %w", err)
	}
	return b, nil
}

// tries has each fake go through the gates in pods of its own, and the verdicts are there
// once all of them are done. one is what j.one made.
func (s *Sandbox) tries(j SpecJob, b specBase, fakes []problems.Fake, one *oneIsEnough) (tries []func(context.Context) error, verdicts []*problems.Verdict) {
	verdicts = make([]*problems.Verdict, len(fakes))
	bases := fakeBases{git: s.Git, repo: j.Repo, base: b}
	for i, fk := range fakes {
		tries = append(tries, func(ctx context.Context) error {
			on, err := bases.of(ctx, fk.Patch)
			if err != nil {
				return fmt.Errorf("fake %s: %w", fk.Label(), err)
			}
			v, err := one.try(fk, func(mustsOnly bool) (*problems.Verdict, error) {
				on := on
				if one != nil && !mustsOnly {
					on.turn-- // before those that are over soon, as it takes several times as long
				}
				return s.fake(ctx, j.Spec, on, fk.Patch, mustsOnly)
			})
			if err != nil {
				return fmt.Errorf("fake %s: %w", fk.Label(), err)
			}
			verdicts[i] = v
			return nil
		})
	}
	return tries, verdicts
}

// fakeBases has what the pods get that a spec check's fakes run in: the spec's base, or for
// one that no longer applies to that, an earlier commit of its branch
// (problems.Checker.FakeBase), which is packed once.
type fakeBases struct {
	git, repo string
	base      specBase

	mu      sync.Mutex
	earlier map[string]specBase
}

func (f *fakeBases) of(ctx context.Context, patch []byte) (specBase, error) {
	f.mu.Lock() // one at a time, since all of a check's fakes ask at the same moment
	defer f.mu.Unlock()
	commit, err := problems.Checker{Git: f.git}.FakeBase(ctx, f.repo, f.base.commit, patch)
	if err != nil || commit == f.base.commit {
		return f.base, err
	}
	b, ok := f.earlier[commit]
	if !ok {
		b = f.base
		b.commit, b.skips = commit, nil // nobody has seen what skips there
		if b.pack, err = packCommit(ctx, firstOf(f.git, "git"), f.repo, commit); err != nil {
			return specBase{}, err
		}
		if f.earlier == nil {
			f.earlier = map[string]specBase{}
		}
		f.earlier[commit] = b
	}
	return b, nil
}

const (
	// maxCompiled is how much a build phase's pod may send, in bytes. The pods
	// after it get it with the rest of a check, up to DefaultMaxJob in all.
	maxCompiled = 384 << 20
	// startsWith is how much a build phase's pod may start off with. It sends all of
	// that back, with what it added, so that has to end somewhere: what was compiled
	// for bases that are long gone is still in there.
	startsWith = 256 << 20
)

// build is what the pods of a spec check start off with, and done is to be called once
// they are through. A pod of its own compiles the spec's base, if that isn't there yet from
// a check before or beside this one, and saves the pods for that many fakes more than it
// takes. Without it the check goes on, and only takes longer.
func (s *Sandbox) build(ctx context.Context, spec problems.Loaded, b specBase, fakes int) (built *compiled, done func()) {
	if spec.IsNode() {
		return nil, func() {} // go compiles nothing for it
	}
	was, done := s.kept.take()
	if fakes < 2 || was.has(b.commit, spec.TestPackages()) {
		return was, done
	}
	through, err := s.builds.wait(ctx, 1, b.turn)
	if err != nil {
		return was, done
	}
	defer through()
	done()
	if was, done = s.kept.take(); was.has(b.commit, spec.TestPackages()) {
		return was, done
	}
	start := time.Now()
	c, n, err := s.compile(ctx, spec, b, was)
	if err != nil {
		slog.WarnContext(ctx, "compile a spec's base", "task", spec.Metadata.Name, "err", err)
		if ctx.Err() == nil {
			s.kept.drop(was) // the next one starts without it, in case it is what went wrong
		}
		return was, done
	}
	slog.InfoContext(ctx, "compiled a spec's base", "task", spec.Metadata.Name, "entries", n, "bytes", c.size, "took", time.Since(start))
	done()
	return s.kept.keep(c)
}

// compile has a pod compile a spec's base. It starts off with was, so it compiles only
// what that lacks, and what comes back has all that go may take from either. n is how many
// entries of a build cache that are. No other pod goes before this one: whoever wants what
// it compiles does nothing until then.
func (s *Sandbox) compile(ctx context.Context, spec problems.Loaded, b specBase, was *compiled) (c *compiled, n int, err error) {
	f, err := os.CreateTemp(s.Dir, "compiled-*.tar")
	if err != nil {
		return nil, 0, err
	}
	// It goes when it is closed, also if this program ends before.
	if err := os.Remove(f.Name()); err != nil {
		_ = f.Close()
		return nil, 0, err
	}
	defer func() {
		if err != nil {
			_ = f.Close()
		}
	}()
	c = &compiled{file: f, commit: b.commit, packages: spec.TestPackages()}
	if was != nil && was.size > startsWith {
		was = nil
	}
	if was != nil && was.commit == b.commit {
		c.packages = append(c.packages, was.packages...)
	}
	b.built, b.turn = was, first
	err = s.send(ctx, spec.Timeout, request{Phase: PhaseBuild, Base: b.commit, Spec: b.spec}, b, nil, func(body io.Reader) error {
		n, err = copyCompiled(f, body, maxCompiled)
		return err
	})
	if err != nil {
		return nil, 0, err
	}
	c.size, err = f.Seek(0, io.SeekCurrent)
	return c, n, err
}

// copyCompiled copies a build phase's answer to w, at most so many bytes, and returns
// how many entries it has. What isn't whole, or has anything but entries of a build
// cache, is an error here, since the pods that get it would refuse the whole check.
func copyCompiled(w io.Writer, body io.Reader, most int64) (entries int, err error) {
	in := &io.LimitedReader{R: body, N: most + 1}
	all := io.TeeReader(in, w)
	tr := tar.NewReader(all)
	for {
		hdr, err := tr.Next()
		if in.N == 0 {
			return entries, fmt.Errorf("it is larger than %d bytes", most)
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return entries, err
		}
		if name, ok := strings.CutPrefix(hdr.Name, dirCache+"/"); !ok || !cacheEntry.MatchString(name) || hdr.Typeflag != tar.TypeReg {
			return entries, fmt.Errorf("it has an entry %q, which no build cache has", hdr.Name)
		}
		entries++
	}
	if n, err := io.Copy(io.Discard, all); err != nil || n > 0 {
		return entries, fmt.Errorf("%d bytes follow its end: %w", n, err)
	}
	return entries, nil
}

// call claims a pod, sends it one phase of the check and returns its
// answer. A pod that couldn't check is an error, of the same kind as the
// check's own error was.
func (s *Sandbox) call(ctx context.Context, timeout time.Duration, req request, b specBase, patch []byte) (response, error) {
	var out response
	err := s.send(ctx, timeout, req, b, patch, func(body io.Reader) error {
		if err := json.NewDecoder(io.LimitReader(body, maxAnswer)).Decode(&out); err != nil {
			return fmt.Errorf("the check executor's answer: %w", err)
		}
		if err := out.answers(req.Phase); err != nil {
			return err
		}
		if req.Phase == PhaseSpec {
			b.skips.are(out.Skips) // now, since a fake's pod may begin as soon as this one is through
		}
		return nil
	})
	if err != nil {
		return response{}, err
	}
	return out, nil
}

// maxAnswer is how much JSON an executor may answer with, in bytes.
const maxAnswer = 64 << 20

// tarEnd is what a tar stream ends with, in bytes. Another one can follow in its place.
const tarEnd = 1024

// send claims a pod once it is this one's turn, sends it one phase of the check, with what b
// has, and has read take its answer. The error is a goneError if the pod got all of that and
// then went away, or never answered.
func (s *Sandbox) send(ctx context.Context, timeout time.Duration, req request, b specBase, patch []byte, read func(io.Reader) error) error {
	done, err := s.places.wait(ctx, max(1, s.AtOnce), b.turn)
	if err != nil {
		return err
	}
	defer done()
	if b.placed != nil {
		b.placed()
	}
	if req.Phase == PhaseFake {
		req.SkipAnyway = b.skips.known()
	}
	job, size, err := tarJob(req, b.pack, patch, b.files)
	if err != nil {
		return err
	}
	end, more := io.Reader(bytes.NewReader(make([]byte, tarEnd))), int64(tarEnd)
	if b.built != nil {
		end, more = io.NewSectionReader(b.built.file, 0, b.built.size), b.built.size
	}
	body := io.MultiReader(job, end)
	size += more
	lifetime := timeout + checkAllowance
	// It ends no later than the pod does by itself, whose time begins with the claim.
	pctx, cancel := context.WithTimeout(ctx, lifetime)
	defer cancel()
	url, release, err := s.Pods.Claim(ctx, lifetime)
	if err != nil {
		return err
	}
	defer release()
	sent := &stream{Reader: body}
	hreq, err := http.NewRequestWithContext(pctx, http.MethodPost, strings.TrimRight(url, "/")+CheckPath, sent)
	if err != nil {
		return err
	}
	hreq.ContentLength = size
	hreq.Header.Set("Content-Type", "application/x-tar")
	hc := s.HTTP
	if hc == nil {
		hc = &http.Client{Transport: &http.Transport{Proxy: nil}}
	}
	gone := func(err error) error {
		if ctx.Err() != nil {
			return err // nobody waits for the answer any more
		}
		g := &goneError{err: err, times: 1}
		if pctx.Err() != nil {
			g.after = lifetime
		}
		return g
	}
	hres, err := hc.Do(hreq)
	if err != nil {
		err = fmt.Errorf("the check executor: %w", err)
		if sent.whole.Load() {
			return gone(err)
		}
		return err
	}
	defer func() { _ = hres.Body.Close() }()
	answer := &stream{Reader: hres.Body}
	var out response
	if hres.StatusCode == http.StatusOK {
		err = read(answer)
	} else if err = json.NewDecoder(io.LimitReader(answer, maxAnswer)).Decode(&out); err != nil {
		err = fmt.Errorf("the check executor's answer (%s): %w", hres.Status, err)
	} else {
		err = out.err(hres.Status)
	}
	if err != nil && answer.broke.Load() {
		return gone(err)
	}
	return err
}

// answers checks that the response has what a phase answers with, and
// nothing else.
func (r response) answers(phase string) error {
	want := map[string]string{PhaseGates: "gates isn't a verdict", PhaseFake: "gates of a fake isn't a verdict", PhaseRerun: "second run isn't its report",
		PhaseHoldout: "hidden run isn't a report", PhaseCoverage: "run with coverage isn't its report", PhaseSpec: "runs on the base isn't a card"}
	for p, has := range map[string]bool{PhaseGates: r.Verdict != nil, PhaseRerun: r.Rerun != nil, PhaseHoldout: r.Report != nil,
		PhaseCoverage: r.Coverage != nil, PhaseSpec: r.Card != nil} {
		if has != (p == phase || p == PhaseGates && phase == PhaseFake) {
			return errors.New("the check executor's answer to the " + want[phase])
		}
	}
	return nil
}

// remoteError is an error a check executor reported, of the kind its
// check's own error was.
type remoteError struct {
	msg  string
	kind error
}

func (e *remoteError) Error() string { return e.msg }
func (e *remoteError) Unwrap() error { return e.kind }

func (r response) err(status string) error {
	msg := firstOf(r.Error, status)
	switch r.Kind {
	case kindHoldout:
		return &problems.HoldoutError{Err: &remoteError{msg: msg, kind: problems.ErrSpec}}
	case kindSpec:
		return &remoteError{msg: msg, kind: problems.ErrSpec}
	case kindEnvironment:
		return &remoteError{msg: "the check executor: " + msg, kind: problems.ErrEnvironment}
	}
	if r.Error == "" {
		return fmt.Errorf("the check executor: %s", status)
	}
	return fmt.Errorf("the check executor: %s: %s", status, r.Error)
}

// packs has the pack of the base that a check began on last. A repository can have one of tens
// of MB, and checks at the same time are mostly on the same base, so they share it.
type packs struct {
	mu     sync.Mutex
	commit string
	pack   []byte
}

// of is packCommit, but for a commit whose pack is there already. Nobody may change what it
// returns.
func (p *packs) of(ctx context.Context, git, repo, commit string) ([]byte, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.commit != commit {
		pack, err := packCommit(ctx, git, repo, commit)
		if err != nil {
			return nil, err
		}
		p.commit, p.pack = commit, slices.Clip(pack)
	}
	return p.pack, nil
}

// packCommit packs commit with its tree and everything in it, and nothing
// of its history: enough for a fresh repository to check it out.
func packCommit(ctx context.Context, git, repo, commit string) ([]byte, error) {
	tree, err := gitIn(ctx, git, repo, nil, "rev-parse", "--verify", "--quiet", commit+"^{tree}")
	if err != nil {
		return nil, err
	}
	entries, err := gitIn(ctx, git, repo, nil, "ls-tree", "-r", "-t", "-z", "--full-tree", commit)
	if err != nil {
		return nil, err
	}
	ids := []string{commit, strings.TrimSpace(string(tree))}
	for e := range strings.SplitSeq(strings.TrimSuffix(string(entries), "\x00"), "\x00") {
		// mode type id<TAB>path; a submodule's commit isn't in this
		// repository, and the scope gate keeps hand-ins off submodules.
		meta, _, _ := strings.Cut(e, "\t")
		if f := strings.Fields(meta); len(f) == 3 && (f[1] == "blob" || f[1] == "tree") {
			ids = append(ids, f[2])
		}
	}
	return gitIn(ctx, git, repo, []byte(strings.Join(ids, "\n")+"\n"), "pack-objects", "--stdout", "-q")
}

func gitIn(ctx context.Context, git, dir string, stdin []byte, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, git, append([]string{"-C", dir, "-c", "core.hooksPath=/dev/null"}, args...)...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

func lockedSources(files []problems.LockedFile) []string {
	var out []string
	for _, f := range files {
		out = append(out, f.Source)
	}
	return out
}

// filesOf reads file and its sources, which are relative to dir, as tar
// entries under prefix, and names file's entry.
func filesOf(prefix, file, dir string, sources []string) (map[string][]byte, string, error) {
	out := map[string][]byte{}
	name := path.Join(prefix, filepath.Base(file))
	b, err := os.ReadFile(file)
	if err != nil {
		return nil, "", err
	}
	out[name] = b
	for _, s := range sources {
		e := path.Join(prefix, s)
		if e == name {
			return nil, "", fmt.Errorf("source %s is the file itself", s)
		}
		if out[e], err = os.ReadFile(filepath.Join(dir, filepath.FromSlash(s))); err != nil {
			return nil, "", err
		}
	}
	return out, name, nil
}

// tarJob is a check's tar stream up to its end (tarEnd), and how long that is. It reads
// the pack from where it is, since that has tens of MB, and a check's pods all get it.
func tarJob(req request, pack, patch []byte, files map[string][]byte) (io.Reader, int64, error) {
	job, err := json.Marshal(req)
	if err != nil {
		return nil, 0, err
	}
	add := func(tw *tar.Writer, name string, b []byte) error {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(b)), Typeflag: tar.TypeReg}); err != nil {
			return err
		}
		if name == entryPack {
			return nil // its content follows
		}
		_, err := tw.Write(b)
		return err
	}
	var before, after bytes.Buffer
	tw := tar.NewWriter(&before)
	if err := errors.Join(add(tw, entryJob, job), add(tw, entryPack, pack)); err != nil {
		return nil, 0, err
	}
	tw = tar.NewWriter(&after)
	if req.Phase != PhaseBuild && req.Phase != PhaseSpec {
		if err := add(tw, entryPatch, patch); err != nil {
			return nil, 0, err
		}
	}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		if err := add(tw, name, files[name]); err != nil {
			return nil, 0, err
		}
	}
	if err := tw.Flush(); err != nil {
		return nil, 0, err
	}
	const block = 512 // which each entry fills up
	rest := make([]byte, (block-len(pack)%block)%block)
	size := before.Len() + len(pack) + len(rest) + after.Len()
	return io.MultiReader(&before, bytes.NewReader(pack), bytes.NewReader(rest), &after), int64(size), nil
}

func firstOf(s ...string) string {
	for _, x := range s {
		if x != "" {
			return x
		}
	}
	return ""
}
