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

const functionsHelp = `usage: flyerbase functions <command>

  status [-json] [F]            print how far each function is: how many events wait for it and
                                since when, how many it is working on, how many of those were
                                tried before, when it last finished one and how many failed.
                                With F, this one with what it listens to and its limits.
                                -fail-over N ends with an error if more than N events wait
  reached [-version N] [-json] <path>
                                print how far each function is that listens to the document,
                                such as orders/o1, with its newest change or with change N:
                                waiting, given (it may be working on it), finished, failed,
                                sent again, or newer: it began to listen after the change
  failed [-function F] [-json]  list the events that functions didn't take, for 14 days, and why
  failed [-json] <id>           show one of them with its event, which can hold personal data
  resend <id>                   send one to the function that failed on it once more
  resend -function F            send it all that it failed on
  forget <id>                   take one off that list and delete its event, so that
                                nobody can send it again
  forget -function F            the same for all that F failed on
  triggers -url NAME=URL... PATH...
                                print the triggers.json with which flyerbase-dispatcher
                                sends the events of these functions to these addresses,
                                to try them on your computer. PATH is a file with Function
                                resources, or a directory with .yaml and .yml files
  deploy -namespace NS -codebase NAME [flags] PATH...
                                make the namespace's Functions of this codebase those of PATH:
                                creates and changes them, all or none if the cluster refuses
                                one, and waits until each is ready. PATH is as for triggers
  secrets set|access|get|destroy|prune
                                the passwords and keys of a codebase's functions
                                (flyerbase functions secrets -h)
  logs -url URL [flags] NAME, or logs -project P -env E [flags] NAME
                                print what the Function NAME wrote, also after its pods are
                                gone, from the log store of deploy/observability/logs: with
                                your sign-in through the environment's API, or straight
                                through the cluster
  conformance [-outside ADDR [-event FILE]] <url>
                                check an event function against the dispatcher's protocol,
                                and with -outside that it posts to another service only once

F is the whole name of the function's trigger: fn-thumbnails for the Function
thumbnails (docs/functions.md#dead-letters).
Flags of status, reached, failed, resend and forget: -nats URL (or $FLYERBASE_NATS_URL) -project P -env E
Flags of reached: -database D (default default) -shards N (how many the database has, default 1)
Flags of triggers: -url NAME=URL (once for each function) -project P -env E
Flags of deploy: -env-file FILE (variables for every function; a later FILE wins)
  -context NAME (of kubeconfig) -only A,B (just these) -dry-run (only say what would change)
  -prune (delete the codebase's Functions that PATH doesn't have) -wait D (default 5m, 0 for not at all)
  -take-over (change Functions that aren't of a codebase, or of another one)
Flags of logs: -since D (default 1h) -n N (the newest N lines, default 100) -revision R
  -severity S (S and worse, such as WARNING) -field NAME=VALUE (may be repeated)
  -text WORDS (in the message) -builds (what its builds wrote instead) -json
  with -url: your token in $FLYERBASE_TOKEN or -token-file FILE, or
  -refresh-token-file FILE -auth-url URL, as for flyerbase data
  with -project and -env: -context NAME (of kubeconfig) or -logs-url URL (of the store)

conformance sends binary-mode CloudEvents the way the dispatcher does and
checks the answers (docs/functions.md#conformance):

`

// functionsUsage is the help, with every check of conformance.
func functionsUsage() string {
	usage := functionsHelp
	for _, c := range conformance.Checks {
		usage += fmt.Sprintf("  %-17s %s\n", c.Name, c.Doc)
	}
	usage += `
With -outside ADDR it also plays the ledger that the function posts to: start the
function with ADDR, such as 127.0.0.1:9099, as the address of that service. Then
these are checked too:

`
	for _, c := range conformance.OutsideChecks {
		usage += fmt.Sprintf("  %-21s %s\n", c.Name, c.Doc)
	}
	return usage + `
Flags of conformance: -timeout D (whole run, default 1m) -outside ADDR
  -event FILE (with -outside: send the event in FILE, in CloudEvents' JSON, for a
  function that does nothing with the usual one)`
}

var errNonConformant = errors.New("function does not conform")

func functionsCmd(args []string, stdout io.Writer) error {
	usage := func() { fmt.Fprintln(os.Stderr, functionsUsage()) }
	if len(args) == 0 {
		usage()
		return errors.New("missing command")
	}
	switch args[0] {
	case "failed", "resend", "forget":
		return failuresCmd(args[0], args[1:], usage, stdout)
	case "status":
		return functionsStatusCmd(args[1:], usage, stdout)
	case "reached":
		return functionsReachedCmd(args[1:], usage, stdout)
	case "triggers":
		return functionsTriggersCmd(args[1:], usage, stdout)
	case "deploy":
		return functionsDeployCmd(args[1:], usage, stdout)
	case "logs":
		return functionsLogsCmd(args[1:], usage, stdout)
	case "secrets":
		return functionsSecretsCmd(args[1:], os.Stdin, stdout, os.Stderr)
	case "conformance":
	default:
		usage()
		return errors.New("unknown command")
	}
	fs := flag.NewFlagSet("functions conformance", flag.ContinueOnError)
	fs.Usage = usage
	timeout := fs.Duration("timeout", time.Minute, "time for the whole run")
	outside := fs.String("outside", "", "address at which to play the ledger that the function posts to")
	eventFile := fs.String("event", "", "file with the event to send, in CloudEvents' JSON (needs -outside)")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		fs.Usage()
		return errors.New("want <url>")
	}
	given := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })
	if given["event"] && !given["outside"] {
		return errors.New("-event needs -outside")
	}
	if given["outside"] && *outside == "" {
		return errors.New("-outside needs an address, such as 127.0.0.1:9099")
	}
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	kit := &conformance.Kit{URL: fs.Arg(0)}
	if given["event"] {
		if err := kit.ReadEvent(*eventFile); err != nil {
			return fmt.Errorf("-event: %w", err)
		}
	}
	if given["outside"] {
		ledger, err := conformance.NewLedger(ctx, *outside)
		if err != nil {
			return fmt.Errorf("-outside: %w", err)
		}
		defer func() { _ = ledger.Close() }()
		kit.Ledger = ledger
	}
	res, err := kit.Run(ctx)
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
