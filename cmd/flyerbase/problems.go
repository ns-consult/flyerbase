package main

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
)

const problemsUsage = `usage: flyerbase problems check -spec FILE (-patch FILE | -head REF) [flags]

Checks a hand-in to a shared problem's task against the task's locked
spec. The hand-in is a git diff (-patch, - for stdin) or a commit (-head,
taken as its change since its merge base with the base). The checker
applies it to a clean checkout of the base, refuses changes outside the
task's allowed paths, to protected paths, symlinks and submodules, copies
the locked tests in, and runs go test without module downloads and with a
scrubbed environment. Run go mod download first. See docs/problems.md.

Flags:
  -spec FILE     the task spec (required)
  -patch FILE    the hand-in as a git diff; - reads stdin
  -head REF      the hand-in as a commit or branch, instead of -patch
  -base REV      the commit to check against (default: the spec's base, then HEAD)
  -repo DIR      the git repository (default .)
  -env K=V       add a variable to the tests' environment (repeatable)
  -runner KIND   recorded in the verdict: local (default), ci or sandbox
  -out FILE      write the verdict there instead of stdout

The verdict is JSON; a summary of the gates goes to stderr. Exit status 0
means the hand-in passed, 3 that it failed a gate, and 1 that the check
couldn't run: a bad spec, a locked test that doesn't match its hash, an
unknown commit.`

// errHandInFailed is returned when a hand-in fails a gate; main exits 3.
var errHandInFailed = errors.New("the hand-in failed")

func problemsCmd(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(args) == 0 || args[0] != "check" {
		_, _ = fmt.Fprintln(stderr, problemsUsage)
		return errors.New("want a subcommand: check")
	}
	fs := flag.NewFlagSet("problems check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { _, _ = fmt.Fprintln(stderr, problemsUsage) }
	specFile := fs.String("spec", "", "task spec")
	patchFile := fs.String("patch", "", "hand-in as a git diff, - for stdin")
	head := fs.String("head", "", "hand-in as a commit")
	base := fs.String("base", "", "commit to check against")
	repo := fs.String("repo", ".", "git repository")
	runner := fs.String("runner", "local", "local, ci or sandbox")
	out := fs.String("out", "", "verdict file")
	var env []string
	fs.Func("env", "K=V for the tests' environment (repeatable)", func(s string) error {
		if k, _, ok := strings.Cut(s, "="); !ok || k == "" {
			return fmt.Errorf("%q is not K=V", s)
		}
		env = append(env, s)
		return nil
	})
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	switch {
	case fs.NArg() > 0:
		return fmt.Errorf("unexpected arguments %q", fs.Args())
	case *specFile == "":
		return errors.New("-spec is required")
	case (*patchFile == "") == (*head == ""):
		return errors.New("give one of -patch and -head")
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
	in := problems.Input{Spec: spec, Repo: *repo, Base: *base, Head: *head, Runner: *runner}
	if *patchFile != "" {
		if *patchFile == "-" {
			in.Patch, err = io.ReadAll(stdin)
		} else {
			in.Patch, err = os.ReadFile(*patchFile)
		}
		if err != nil {
			return err
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	v, err := problems.Checker{Env: env}.Check(ctx, in)
	if err != nil {
		return err
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if *out != "" {
		err = os.WriteFile(*out, b, 0o644)
	} else {
		_, err = stdout.Write(b)
	}
	if err != nil {
		return err
	}
	summarize(stderr, v)
	if !v.Passed {
		return errHandInFailed
	}
	return nil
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
			line = "failed: " + g.Detail
		}
		_, _ = fmt.Fprintf(w, "  %-13s %s\n", g.Name, line)
	}
}
