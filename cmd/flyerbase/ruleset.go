package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"

	"github.com/ns-consult/flyerbase/internal/rules/bundle"
)

const rulesetUsage = `usage: flyerbase ruleset push DIR REF
       flyerbase ruleset pull REF@sha256:... DIR

push validates the ruleset in DIR, publishes it as an OCI artifact at REF
(registry/repository[:tag]) and prints the digest reference to pull it by,
and its revision. pull fetches a bundle by digest into DIR, which must be
empty, and checks its files hash to the revision its manifest names.
Registry credentials come from the Docker config (docker login, or a
credential helper such as gcloud's).`

func rulesetCmd(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 || (args[0] != "push" && args[0] != "pull") {
		_, _ = fmt.Fprintln(stderr, rulesetUsage)
		return errors.New("unknown command")
	}
	fs := flag.NewFlagSet("ruleset "+args[0], flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { _, _ = fmt.Fprintln(stderr, rulesetUsage) }
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if fs.NArg() != 2 {
		fs.Usage()
		return errors.New("want two arguments")
	}
	ctx := context.Background()
	if args[0] == "push" {
		ref, rev, err := bundle.Push(ctx, fs.Arg(0), fs.Arg(1))
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(stdout, "%s\t%s\n", ref, rev)
		return nil
	}
	rev, err := bundle.Pull(ctx, fs.Arg(0), fs.Arg(1))
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(stdout, "%s: revision %s\n", fs.Arg(1), rev)
	return nil
}
