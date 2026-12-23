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
       flyerbase ruleset pull [-identity RE [-issuer URL]] REF@sha256:... DIR
       flyerbase ruleset verify -identity RE [-issuer URL] REF@sha256:...

push validates the ruleset in DIR, publishes it as an OCI artifact at REF
(registry/repository[:tag]) and prints the digest reference to pull it by,
and its revision. pull fetches a bundle by digest into DIR, which must be
empty, and checks its files hash to the revision its manifest names.
verify checks the digest carries a keyless Sigstore signature (as cosign
sign attaches it) whose certificate identity matches -identity, a regular
expression, and whose issuer is -issuer (GitHub Actions by default). With
-identity, pull verifies first and writes nothing unless that passes.
Registry credentials come from the Docker config (docker login, or a
credential helper such as gcloud's).`

// rulesetVerifier is swapped in tests, which trust a virtual Sigstore.
var rulesetVerifier = bundle.NewVerifier

func rulesetCmd(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 || (args[0] != "push" && args[0] != "pull" && args[0] != "verify") {
		_, _ = fmt.Fprintln(stderr, rulesetUsage)
		return errors.New("unknown command")
	}
	fs := flag.NewFlagSet("ruleset "+args[0], flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { _, _ = fmt.Fprintln(stderr, rulesetUsage) }
	identity := fs.String("identity", "", "regular expression the signing certificate's identity must match")
	issuer := fs.String("issuer", bundle.GitHubIssuer, "OIDC issuer of the signing certificate")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	want := 2
	if args[0] == "verify" {
		want = 1
		if *identity == "" {
			fs.Usage()
			return errors.New("verify needs -identity")
		}
	}
	if fs.NArg() != want {
		fs.Usage()
		return fmt.Errorf("want %d arguments", want)
	}
	ctx := context.Background()
	if *identity != "" {
		if args[0] == "push" {
			return errors.New("-identity is for pull and verify")
		}
		v, err := rulesetVerifier(bundle.Policy{Identity: *identity, Issuer: *issuer})
		if err != nil {
			return err
		}
		if args[0] == "verify" {
			if err := v.Verify(ctx, fs.Arg(0)); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(stdout, "%s: signed by %s\n", fs.Arg(0), *identity)
			return nil
		}
		rev, err := bundle.Fetch(ctx, fs.Arg(0), fs.Arg(1), v)
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(stdout, "%s: revision %s, signed by %s\n", fs.Arg(1), rev, *identity)
		return nil
	}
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
