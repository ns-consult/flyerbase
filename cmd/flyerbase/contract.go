package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/ns-consult/flyerbase/internal/contract"
)

const contractUsage = `usage: flyerbase contract render <file|dir>...
       flyerbase contract check [-generated FILE] <file|dir>...

Contracts declare data products (docs/contracts.md). render compiles every
Contract manifest found (directories walked) into a flyerbase-env values
fragment on stdout; merge it after the release's own values:

  helm upgrade ... -f values.yaml -f <(flyerbase contract render contracts/)

check compiles them and reports conflicts, missing files and fields not in
a schema. With -generated it also fails when FILE differs from what render
prints, so a committed values file cannot drift from its contracts.
Notes about declared fields nothing enforces yet go to stderr.`

var errDrift = errors.New("generated values are out of date")

func contractCmd(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 || (args[0] != "render" && args[0] != "check") {
		_, _ = fmt.Fprintln(stderr, contractUsage)
		return errors.New("unknown command")
	}
	fs := flag.NewFlagSet("contract "+args[0], flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { _, _ = fmt.Fprintln(stderr, contractUsage) }
	generated := ""
	if args[0] == "check" {
		fs.StringVar(&generated, "generated", "", "committed values file that must equal render's output")
	}
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if fs.NArg() == 0 {
		fs.Usage()
		return errors.New("want contract files or directories")
	}
	cs, err := contract.LoadPaths(fs.Args()...)
	if err != nil {
		return err
	}
	if len(cs) == 0 {
		return errors.New("no Contract manifests found")
	}
	res, err := contract.Compile(cs)
	if err != nil {
		return err
	}
	for _, n := range res.Notes {
		_, _ = fmt.Fprintln(stderr, "note:", n)
	}
	out, err := res.Values.YAML()
	if err != nil {
		return err
	}
	if args[0] == "render" {
		_, err = stdout.Write(out)
		return err
	}
	if generated != "" {
		have, err := os.ReadFile(generated)
		if err != nil {
			return err
		}
		if !bytes.Equal(have, out) {
			return fmt.Errorf("%w: %s (flyerbase contract render %s > %s)", errDrift, generated, strings.Join(fs.Args(), " "), generated)
		}
	}
	_, _ = fmt.Fprintf(stdout, "%d contracts compile\n", len(cs))
	return nil
}
