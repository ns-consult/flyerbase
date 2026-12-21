package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/ns-consult/flyerbase/internal/functions/conformance"
)

const functionsUsage = `usage: flyerbase functions conformance [flags] <url>

Sends binary-mode CloudEvents to an event function the way the dispatcher
does and checks its answers (docs/functions.md#conformance):

`

var errNonConformant = errors.New("function does not conform")

func functionsCmd(args []string, stdout io.Writer) error {
	usage := functionsUsage
	for _, c := range conformance.Checks {
		usage += fmt.Sprintf("  %-17s %s\n", c.Name, c.Doc)
	}
	usage += "\nFlags: -timeout D (whole run, default 1m)"
	if len(args) == 0 || args[0] != "conformance" {
		fmt.Fprintln(os.Stderr, usage)
		return errors.New("unknown command")
	}
	fs := flag.NewFlagSet("functions conformance", flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprintln(os.Stderr, usage) }
	timeout := fs.Duration("timeout", time.Minute, "time for the whole run")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		fs.Usage()
		return errors.New("want <url>")
	}
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	res, err := (&conformance.Kit{URL: fs.Arg(0)}).Run(ctx)
	if err != nil {
		return err
	}
	failed := 0
	for _, r := range res {
		if r.OK {
			_, _ = fmt.Fprintf(stdout, "ok    %s\n", r.Name)
			continue
		}
		failed++
		_, _ = fmt.Fprintf(stdout, "FAIL  %s: %s\n", r.Name, r.Detail)
	}
	if failed > 0 {
		return fmt.Errorf("%w: %d of %d checks failed", errNonConformant, failed, len(res))
	}
	_, _ = fmt.Fprintf(stdout, "%d checks passed\n", len(res))
	return nil
}
