package deskcli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"

	"github.com/ns-consult/flyerbase/internal/problems"
	"github.com/ns-consult/flyerbase/internal/problems/weakspots"
)

const problemsUsage = `usage: flyerbase problems check -spec FILE (-patch FILE | -head REF) [flags]
       flyerbase problems add-tests -spec FILE [-repo DIR]
       flyerbase problems pin -spec FILE [-repo DIR] [-base REV]
       flyerbase problems spec-check -spec FILE [-fake FILE]... [-attack FILE]... [-against REF] [flags]
       flyerbase problems weak-spots -spec FILE -fix FILE [-fix FILE]... [-mistakes] [flags]
       flyerbase problems task [-body FILE] [-repo DIR] [-guest URL -dir DIR]
       flyerbase problems beta -problem NAME [-guest URL] [flags]

check checks a hand-in to a shared problem's task against the task's locked
spec. The hand-in is a git diff (-patch, - for stdin) or a commit (-head,
taken as its change since its merge base with the base). The checker
applies it to a clean checkout of the base, refuses changes outside the
task's allowed paths, to protected paths, symlinks and submodules, and
dependency changes the task doesn't allow, copies the locked tests in, and
runs go test without module downloads and with a scrubbed environment. If
the tests pass, it runs them again with each made to fail, so a hand-in that
writes test results itself is caught. A commit also has to have the locked
tests, as they were locked, since a pull request brings them along: add-tests
puts them in their places. Run go mod download first. See docs/problems.md.

Flags:
  -spec FILE     the task spec (required)
  -patch FILE    the hand-in as a git diff; - reads stdin
  -head REF      the hand-in as a commit or branch, instead of -patch
  -base REV      the commit to check against (default: the spec's base, then HEAD)
  -repo DIR      the git repository (default .)
  -env K=V       add a variable to the tests' environment (repeatable)
  -runner KIND   recorded in the verdict: local (default), ci or sandbox
  -protect GLOB  a path no hand-in may change, on top of the spec's (repeatable)
  -holdout FILE  the spec's pinned holdout: hidden tests that run, in a fresh
                 checkout, once every other gate passed
  -holdout-report FILE
                 write which hidden tests ran and what they printed there;
                 the verdict only says whether they passed. Needs -holdout
  -json          print the whole verdict as JSON, and the summary on stderr
  -out FILE      write the whole verdict to FILE, as JSON
  -markdown FILE add a Markdown summary of the verdict to FILE, such as
                 $GITHUB_STEP_SUMMARY
  -annotate      print a GitHub Actions error for each failed gate, or a notice
                 beside each line to read first, and the summary on stderr

It prints a summary of the gates. For a hand-in that passed, that also says how
much of its new code the tests run, and names the lines that a reviewer reads
first, such as a comparison with a fixed value or code that no test runs: the
tests can't say whether those are right.

Exit status 0
means the hand-in passed, 3 that it failed a gate, and 1 that the check
couldn't run: a bad spec, a locked test that doesn't match its hash, an
unknown commit.

add-tests puts the locked tests of the spec at -spec in their places in the
repository at -repo (default .), over whatever is there. Commit them with your
change, as they are. It says if the newest commit has something at one of those
places that the spec doesn't know of.

pin is for whoever writes a spec. It puts the hash of each test file that the
spec at -spec names into it, where its sha256 goes, and changes nothing else.
Where one takes the place of a file that the repository has, and says so with
replaces, the hash of that file goes there too: from the repository at -repo
(default .), at -base (default: the spec's base, then HEAD). Then it says what
else keeps the desk from taking the spec, if anything does.
Run it again whenever you have changed a test. The other commands refuse a test
that isn't the one the spec has the hash of.

spec-check checks a spec before anyone locks it, and writes its lock card:
what the person confirming the lock reads. With the locked tests in a clean
checkout of the base and no hand-in, each must-pass test has to exist and
not pass, every test has to give the same result in each run, and once more
when it is made to fail as its last step, and every other test has to pass.
Each fake (a hand-in that games the tests: a
hard-coded answer, a special case for the tests' inputs, a stub) has to fail
too: the must-pass tests meet it first, by themselves, and all other tests
only if it passes those. The card also maps the brief's
done-when clauses to tests, rates the allowed paths' risk, and gives a
suggested fix for each finding.

Flags:
  -spec FILE     the task spec (required)
  -fake FILE     a fake hand-in as a git diff (repeatable)
  -attack FILE   a lock assistant's attack on the spec, as JSON, as
                 flyerbase desk attack -json prints it: its fakes are run
                 too, named by the attack, and its flags go on the card
                 (repeatable: give every attack on the spec)
  -against REF   a change that passed the version before, as a commit or branch.
                 The spec adds tests to that version to show what is wrong with
                 the change, so this has to fail them each time
  -runs N        how many times the must-pass tests run on the base (default 3, at
                 most 10)
  -base REV, -repo DIR, -env K=V, -runner KIND, -json and -out FILE
                 as for check

It prints a summary of the card. Exit status 0 means the spec can be locked, 3
that a finding blocks the lock, and 1 that the checks couldn't run.

weak-spots finds what a task's tests leave open, before anyone attacks them.
Whoever writes the tests has a right fix at hand, to see that the task can be
done at all. This starts from it, and it never leaves the machine. Each right
fix has to pass every gate first. Then the must-pass tests run with a note of
what the functions that the fix changes are called with, and the report says
what never varies: a name that is always the same, a list that never has fewer
than 6 entries. A wrong fix that only works for that would pass. With
-mistakes, it also makes one small mistake at a time in and around the fix,
such as a call left out or a loop that stops after one round, and lists the
ones that no test notices, the nearest to the fix first.

Flags:
  -spec FILE     the task spec (required)
  -fix FILE      a right fix as a git diff (required, repeatable). The first is
                 the one to look at the tests with. One more, written another
                 way, shows whether the tests are too strict
  -mistakes      try small mistakes too. Code with a mistake in it then runs on
                 this machine, though no mistake is made in a function that
                 works on files or processes
  -base REV, -repo DIR, -env K=V, -json and -out FILE
                 as for check

It prints a summary of the report. Exit status 0 means that it looked, 3 that
the tests refuse a right fix, and 1 that it couldn't look.

task reads a pull request's body (-body FILE, or stdin) and finds the line
"Task: problems/<problem>/<task>" that makes it a hand-in. It prints that
task's spec file, after checking that the repository at -repo has it and
that it names that problem and task. It prints nothing when no line
declares a task, and fails when one is malformed. With -guest URL, it takes
the version that is locked on the desk at that URL, if a guest can read it
there, and writes it and its tests to the new directory at -dir. The
repository needn't have the task then.

beta keeps the branch that a problem's finished work collects on, which the
problem's branch setting names, and the pull request that releases it. It puts
what passed on top of the main branch, leaves out what doesn't merge or breaks
something, with the reason, and has the repository's CI test the rest. A
workflow runs it over and over: each run takes the steps that the last one's
results allow. With -wait, it goes on by itself while the CI is testing
something for it. A person merges the pull request, and nothing here pushes to
the main branch. With -releases there is none: what the problem's owner
approves on the desk goes to the main branch by itself, once the CI has passed
on exactly that. Of the code that it puts together it runs none. It needs git
2.40 or newer, a clone with the whole history whose remote it may push to, and
a token for GitHub's API in $GITHUB_TOKEN.

Flags:
  -problem NAME      the problem (required)
  -guest URL         read its desk at this URL as a guest. Without it, as the
                     agent signed in with flyerbase desk login (-config FILE)
  -repository NAME   the repository on GitHub, as owner/name (default
                     $GITHUB_REPOSITORY)
  -repo DIR          the clone (default .)
  -remote NAME       what the clone calls GitHub (default origin)
  -main BRANCH       the main branch (default main)
  -ci FILE           the workflow that tests the main branch and pull requests
                     (default ci.yml)
  -candidates FILE   the one that tests what this puts together, which has to run on
                     workflow_dispatch (default: the one of -ci)
  -every DURATION    how old the branch may get while the main one moves on and
                     nothing else is new (default 6h)
  -newest            build it on the main branch's newest commit that the CI passed
                     on now, also while the CI is still on an older one (one step,
                     so without -wait)
  -page URL          the problem's release page, for the pull request to link to
                     (default: the one of the desk at -guest)
  -releases          take what the problem's owner approves on the desk to the
                     main branch, where the clone's remote lets it push
  -wait DURATION     how long to go on, at most, while the CI is testing (default
                     0: take the next steps once)
  -dry-run           look and say what it would do, but push nothing and change
                     nothing on GitHub
  -markdown FILE     add what it did to FILE, such as $GITHUB_STEP_SUMMARY`

// errHandInFailed is returned when a hand-in fails a gate, errNotLockable
// when a spec check finds something that blocks the lock, and errFixRefused
// when a task's tests refuse a right fix.
var (
	errHandInFailed = errors.New("the hand-in failed")
	errNotLockable  = errors.New("the spec can't be locked")
	errFixRefused   = errors.New("the tests refuse a right fix")
)

func problemsCmd(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	calls, _, _ := strings.Cut(problemsUsage, "\n\n")
	if len(args) > 0 {
		switch args[0] {
		case "help", "-h", "-help", "--help":
			_, err := fmt.Fprintln(stdout, problemsUsage)
			return err
		case "check":
			return problemsCheck(args[1:], stdin, stdout, stderr)
		case "add-tests":
			return problemsAddTests(args[1:], stdout, stderr)
		case "pin":
			return problemsPin(args[1:], stdout, stderr)
		case "spec-check":
			return problemsSpecCheck(args[1:], stdout, stderr)
		case "weak-spots":
			return problemsWeakSpots(args[1:], stdout, stderr)
		case "task":
			return newDeskCLI(stdin, stdout, stderr).pullTask(args[1:])
		case "beta":
			return newDeskCLI(stdin, stdout, stderr).beta(args[1:])
		}
	}
	_, _ = fmt.Fprintf(stderr, "%s\n\nflyerbase problems help says what each does.\n", calls)
	const names = "check, add-tests, pin, spec-check, weak-spots, task or beta"
	if len(args) > 0 {
		return fmt.Errorf("unknown command %q: want %s", args[0], names)
	}
	return errors.New("want a subcommand: " + names)
}

// problemsAddTests puts a task's locked tests in their places in a checkout.
func problemsAddTests(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("problems add-tests", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { _, _ = fmt.Fprintln(stderr, problemsHelp("add-tests")) }
	specFile := fs.String("spec", "", "task spec")
	repo := fs.String("repo", ".", "git repository")
	if err := fs.Parse(args); err != nil {
		return err
	}
	switch {
	case fs.NArg() > 0:
		return fmt.Errorf("unexpected arguments %q", fs.Args())
	case *specFile == "":
		return errors.New("-spec is required")
	}
	spec, err := problems.Load(*specFile)
	if err != nil {
		return err
	}
	paths, changed, err := problems.Checker{}.AddTests(context.Background(), *repo, spec)
	if err != nil {
		return err
	}
	if len(paths) == 0 {
		_, err = fmt.Fprintln(stdout, "The task locks no test files, so there is nothing to add.")
		return err
	}
	if _, err := fmt.Fprintf(stdout, "The locked tests are in their places. Commit them with your change, as they are:\n  %s\n", strings.Join(paths, "\n  ")); err != nil || len(changed) == 0 {
		return err
	}
	_, err = fmt.Fprintf(stdout, "\nThe newest commit here has something else than these tests were written to take the place of:\n  %s\n"+
		"If that is an earlier version of the task's tests, all is well. If it is the repository's own, the check refuses\n"+
		"every change, since it would go away: give the task back with spec_seems_wrong.\n", strings.Join(changed, "\n  "))
	return err
}

// problemsPin puts the hashes of a spec's test files into its spec file, and
// checks that the desk would take it.
func problemsPin(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("problems pin", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { _, _ = fmt.Fprintln(stderr, problemsHelp("pin")) }
	specFile := fs.String("spec", "", "task spec")
	repo := fs.String("repo", ".", "git repository")
	base := fs.String("base", "", "commit whose files the tests take the place of")
	if err := fs.Parse(args); err != nil {
		return err
	}
	switch {
	case fs.NArg() > 0:
		return fmt.Errorf("unexpected arguments %q", fs.Args())
	case *specFile == "":
		return errors.New("-spec is required")
	}
	pinned, err := problems.Checker{}.Pin(context.Background(), *repo, *base, *specFile)
	if err != nil {
		return err
	}
	if len(pinned) == 0 {
		_, err = fmt.Fprintln(stdout, "The spec has the hashes of its tests as they are.")
	} else {
		_, err = fmt.Fprintf(stdout, "The spec now has the hash of:\n  %s\n", strings.Join(pinned, "\n  "))
	}
	if err != nil {
		return err
	}
	spec, err := problems.Load(*specFile)
	if err == nil {
		_, _, err = spec.Version()
	}
	return err
}

func problemsCheck(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("problems check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { _, _ = fmt.Fprintln(stderr, problemsHelp("check")) }
	specFile := fs.String("spec", "", "task spec")
	patchFile := fs.String("patch", "", "hand-in as a git diff, - for stdin")
	head := fs.String("head", "", "hand-in as a commit")
	base := fs.String("base", "", "commit to check against")
	repo := fs.String("repo", ".", "git repository")
	runner := fs.String("runner", "local", "local, ci or sandbox")
	asJSON := fs.Bool("json", false, "print the verdict as JSON, and the summary on stderr")
	out := fs.String("out", "", "file for the verdict as JSON")
	markdown := fs.String("markdown", "", "file to add a Markdown summary to")
	annotate := fs.Bool("annotate", false, "print GitHub Actions errors for failed gates, and notices beside the lines to read first")
	holdout := fs.String("holdout", "", "the spec's pinned holdout")
	holdoutReport := fs.String("holdout-report", "", "file for the hidden tests' results")
	var protect []string
	fs.Func("protect", "a path no hand-in may change (repeatable)", func(s string) error {
		protect = append(protect, s)
		return nil
	})
	env := envFlag(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	switch {
	case fs.NArg() > 0:
		return fmt.Errorf("unexpected arguments %q", fs.Args())
	case *specFile == "":
		return errors.New("-spec is required")
	case (*patchFile == "") == (*head == ""):
		return errors.New("give one of -patch and -head")
	case *annotate && *asJSON:
		return errors.New("-annotate and -json both print on stdout: give -out for the verdict")
	case *holdoutReport != "" && *holdout == "":
		return errors.New("-holdout-report needs -holdout")
	}
	switch *runner {
	case "local", "ci", "sandbox":
	default:
		return fmt.Errorf("-runner %q: want local, ci or sandbox", *runner)
	}
	in := problems.Input{Repo: *repo, Base: *base, Head: *head, PullRequest: *head != "", Runner: *runner, Protected: protect, Coverage: true}
	if *holdout != "" {
		h, err := problems.LoadHoldout(*holdout)
		if err != nil {
			return err
		}
		in.Holdout = &h
	}
	v, err := runCheck(stdin, in, *specFile, *patchFile, *env)
	if err != nil {
		// Say why where CI shows it, then fail as before.
		if *markdown != "" {
			_ = appendFile(*markdown, problems.MarkdownError(err))
		}
		if *annotate {
			_, _ = fmt.Fprintln(stdout, problems.AnnotationError(err))
		}
		return err
	}
	if *holdoutReport != "" {
		// Written even when the hidden tests didn't run, so a stale
		// report never stands for this check.
		b, err := json.MarshalIndent(v.HoldoutReport(), "", "  ")
		if err != nil {
			return err
		}
		if err := os.WriteFile(*holdoutReport, append(b, '\n'), 0o600); err != nil {
			return err
		}
		if err := os.Chmod(*holdoutReport, 0o600); err != nil { // WriteFile keeps an old file's mode
			return err
		}
	}
	if err := inJSON(v, *asJSON, *out, 0o644, stdout); err != nil {
		return err
	}
	if *asJSON || *annotate {
		summarize(stderr, v)
	} else {
		summarize(stdout, v)
	}
	if *markdown != "" {
		if err := appendFile(*markdown, problems.Markdown(v)); err != nil {
			return err
		}
	}
	if *annotate {
		for _, a := range problems.Annotations(v) {
			_, _ = fmt.Fprintln(stdout, a)
		}
	}
	if !v.Passed {
		return errHandInFailed
	}
	return nil
}

// runCheck loads the spec and the hand-in and checks it.
func runCheck(stdin io.Reader, in problems.Input, specFile, patchFile string, env []string) (*problems.Verdict, error) {
	spec, err := problems.Load(specFile)
	if err != nil {
		return nil, err
	}
	in.Spec = spec
	if patchFile != "" {
		if patchFile == "-" {
			in.Patch, err = io.ReadAll(stdin)
		} else {
			in.Patch, err = os.ReadFile(patchFile)
		}
		if err != nil {
			return nil, err
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	return problems.Checker{Env: env}.Check(ctx, in)
}

// appendFile adds s to the end of file, as GitHub expects for a job summary.
func appendFile(file, s string) error {
	f, err := os.OpenFile(file, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(s); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// envFlag adds the repeatable -env K=V flag.
func envFlag(fs *flag.FlagSet) *[]string {
	var env []string
	fs.Func("env", "K=V for the tests' environment (repeatable)", func(s string) error {
		if k, _, ok := strings.Cut(s, "="); !ok || k == "" {
			return fmt.Errorf("%q is not K=V", s)
		}
		env = append(env, s)
		return nil
	})
	return &env
}

// problemsSpecCheck checks a spec before it is locked and writes its lock
// card.
func problemsSpecCheck(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("problems spec-check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { _, _ = fmt.Fprintln(stderr, problemsHelp("spec-check")) }
	specFile := fs.String("spec", "", "task spec")
	base := fs.String("base", "", "commit to check against")
	repo := fs.String("repo", ".", "git repository")
	runner := fs.String("runner", "local", "local, ci or sandbox")
	runs := fs.Int("runs", problems.DefaultRuns, "how many times the must-pass tests run on the base")
	asJSON := fs.Bool("json", false, "print the card as JSON, and the summary on stderr")
	out := fs.String("out", "", "file for the card as JSON")
	env := envFlag(fs)
	var fakes, attacks []string
	fs.Func("attack", "a lock assistant's attack, as JSON (repeatable)", func(s string) error {
		attacks = append(attacks, s)
		return nil
	})
	fs.Func("fake", "a fake hand-in as a git diff (repeatable)", func(s string) error {
		fakes = append(fakes, s)
		return nil
	})
	against := fs.String("against", "", "a change that the spec's tests are to fail, as a commit")
	if err := fs.Parse(args); err != nil {
		return err
	}
	switch {
	case fs.NArg() > 0:
		return fmt.Errorf("unexpected arguments %q", fs.Args())
	case *specFile == "":
		return errors.New("-spec is required")
	case *runs < 1 || *runs > problems.MaxRuns:
		return fmt.Errorf("-runs %d: want 1 to %d", *runs, problems.MaxRuns)
	}
	switch *runner {
	case "local", "ci", "sandbox":
	default:
		return fmt.Errorf("-runner %q: want local, ci or sandbox", *runner)
	}
	spec, err := problems.Load(*specFile)
	if err != nil {
		return err
	}
	in := problems.SpecInput{Spec: spec, Repo: *repo, Base: *base, Runs: *runs, Runner: *runner}
	for _, f := range fakes {
		b, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		in.Fakes = append(in.Fakes, problems.Fake{Name: f, Patch: b})
	}
	for _, f := range attacks {
		b, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		var r problems.AttackRecord
		if err := json.Unmarshal(b, &r); err != nil {
			return fmt.Errorf("-attack %s: %w", f, err)
		}
		in.Attacks = append(in.Attacks, r)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	c := problems.Checker{Env: *env}
	if *against != "" {
		r, err := c.Resolve(ctx, problems.Input{Spec: spec, Repo: *repo, Base: *base, Head: *against})
		if err != nil {
			return err
		}
		in.Against = &problems.Fake{Name: *against, Patch: r.Patch}
	}
	card, err := c.SpecCheck(ctx, in)
	if err != nil {
		return err
	}
	if err := inJSON(card, *asJSON, *out, 0o644, stdout); err != nil {
		return err
	}
	if *asJSON {
		stdout = stderr
	}
	_, _ = io.WriteString(stdout, card.Summary())
	if !card.Lockable {
		return errNotLockable
	}
	return nil
}

// problemsWeakSpots says what a task's tests leave open, from a right fix.
func problemsWeakSpots(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("problems weak-spots", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { _, _ = fmt.Fprintln(stderr, problemsHelp("weak-spots")) }
	specFile := fs.String("spec", "", "task spec")
	base := fs.String("base", "", "commit the fixes are for")
	repo := fs.String("repo", ".", "git repository")
	mistakes := fs.Bool("mistakes", false, "also try small mistakes around the fix")
	asJSON := fs.Bool("json", false, "print the report as JSON, and the summary on stderr")
	out := fs.String("out", "", "file for the report as JSON")
	env := envFlag(fs)
	var fixes []string
	fs.Func("fix", "a right fix as a git diff (repeatable)", func(s string) error {
		fixes = append(fixes, s)
		return nil
	})
	if err := fs.Parse(args); err != nil {
		return err
	}
	switch {
	case fs.NArg() > 0:
		return fmt.Errorf("unexpected arguments %q", fs.Args())
	case *specFile == "":
		return errors.New("-spec is required")
	case len(fixes) == 0:
		return errors.New("-fix is required: a right fix to look at the tests with")
	}
	spec, err := problems.Load(*specFile)
	if err != nil {
		return err
	}
	in := weakspots.Input{Spec: spec, Repo: *repo, Base: *base, Mistakes: *mistakes}
	for _, f := range fixes {
		b, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		in.Fixes = append(in.Fixes, weakspots.Fix{Name: f, Patch: b})
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	finder := weakspots.Finder{Checker: problems.Checker{Env: *env}, Progress: func(what string) { _, _ = fmt.Fprintln(stderr, what+" ...") }}
	report, err := finder.Find(ctx, in)
	if err != nil {
		return err
	}
	if err := inJSON(report, *asJSON, *out, 0o600, stdout); err != nil {
		return err
	}
	_, _ = fmt.Fprintln(stderr) // what it was at ends here
	if *asJSON {
		stdout = stderr
	}
	_, _ = io.WriteString(stdout, report.Summary())
	if !report.Accepted() {
		return errFixRefused
	}
	return nil
}

// inJSON writes all that a check found as JSON, for programs: to stdout, if asked for, and to
// the file out, if there is one. It runs to many times the summary that people and agents
// read.
func inJSON(found any, show bool, out string, mode os.FileMode, stdout io.Writer) error {
	b, err := json.MarshalIndent(found, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if out != "" {
		if err := os.WriteFile(out, b, mode); err != nil {
			return err
		}
	}
	if show {
		_, err = stdout.Write(b)
	}
	return err
}

// summarize prints one line per gate.
func summarize(w io.Writer, v *problems.Verdict) {
	result := "passed"
	if !v.Passed {
		result = "failed"
	}
	_, _ = fmt.Fprintf(w, "hand-in for %s %s (base %.12s, patch %.12s)\n", v.Task, result, v.Base, v.Patch.SHA256)
	for _, g := range v.Gates {
		line := "passed"
		if !g.Passed {
			line = "failed"
		}
		if g.Detail != "" {
			line += ": " + g.Detail
		}
		_, _ = fmt.Fprintf(w, "  %-13s %s\n", g.Name, line)
	}
	if s := v.SkippedText(); s != "" {
		_, _ = fmt.Fprintf(w, "  %s\n", s)
	}
	if s := v.CoverageText(); s != "" {
		_, _ = fmt.Fprintf(w, "  %s\n", s)
	}
	if v.Passed && v.Demo != nil {
		_, _ = fmt.Fprintf(w, "What its demo shows whoever approves it:\n  %s\n", strings.ReplaceAll(printable(v.Demo.Text(), true), "\n", "\n  "))
	}
	_, _ = io.WriteString(w, v.ReadFirstText())
}
