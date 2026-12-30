package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/config"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/natsconn"
)

const configUsage = `usage: flyerbase config [flags] <command>

  check <file|->             check a flag set file locally before publishing; it needs no NATS
  publish <set> <file|->     publish a flagd flag set as a new revision (no-op if unchanged);
                             with -dry-run, only print what it would change
  get <set>                  print the current flag set
  history <set>              list kept revisions, oldest first
  diff <set> <revision>      print what a rollback to this revision would change;
                             with a second revision, what changes from the first to it
  rollback <set> <revision>  republish an earlier revision as a new one
  import <file|->            print a Firebase Remote Config template as a flag set,
                             to look at and publish; it needs no NATS

Each revision is a dev.flyerbase.config.v1.updated event on FB_{P}_{E}_CONFIG.
Flags: -nats URL -project P -env E -replicas N -json -dry-run

A CI job without a key for NATS goes through the environment's API with its own
identity token (docs/config.md, "Publishing from CI"):
  -url https://API-HOST [-auth-url URL] [-job-token-file FILE] [-audience A]`

// flagSets is what the config commands need: config.Env does it with NATS,
// config.Remote over the deploy API.
type flagSets interface {
	Current(ctx context.Context, set string) (*config.Revision, error)
	History(ctx context.Context, set string) ([]config.Revision, error)
	Diff(ctx context.Context, set string, revisions ...string) (*config.RevisionDiff, error)
	DryRun(ctx context.Context, set string, raw []byte) (string, error)
	Publish(ctx context.Context, set string, raw []byte, o event.Origin) (*config.Revision, error)
	Rollback(ctx context.Context, set, revision string, o event.Origin) (*config.Revision, error)
}

func configCmd(args []string, stdin io.Reader, stdout io.Writer) error {
	fs := flag.NewFlagSet("config", flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprintln(os.Stderr, configUsage) }
	natsURL := fs.String("nats", envOr("FLYERBASE_NATS_URL", nats.DefaultURL), "NATS URL")
	project := fs.String("project", "demo", "project")
	env := fs.String("env", "dev", "environment")
	replicas := fs.Int("replicas", 1, "config stream replicas, if this creates the stream")
	asJSON := fs.Bool("json", false, "print JSON")
	dryRun := fs.Bool("dry-run", false, "publish: print what would change, publish nothing")
	remote := addRemoteFlags(fs)
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return err
		}
		if fs.NArg() == 0 {
			break
		}
		pos = append(pos, fs.Arg(0))
		args = fs.Args()[1:]
	}
	want := map[string]int{"check": 2, "publish": 3, "get": 2, "history": 2, "diff": 3, "rollback": 3, "import": 2}
	if len(pos) == 0 || want[pos[0]] != len(pos) && (pos[0] != "diff" || len(pos) != 4) {
		fs.Usage()
		return errors.New("missing or wrong arguments")
	}
	if *dryRun && pos[0] != "publish" {
		return fmt.Errorf("-dry-run is for publish, not for %s", pos[0])
	}
	if *dryRun && *asJSON {
		return errors.New("-dry-run has no JSON to print: leave out -json")
	}
	if pos[0] == "import" {
		return importConfigFile(pos[1], stdin, stdout, os.Stderr)
	}
	if pos[0] == "check" {
		return checkConfigFile(pos[1], stdin, stdout, *asJSON)
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	api, err := remote.open(fs, *project, *env)
	if err != nil {
		return err
	}
	var ce flagSets
	create := func(context.Context) error { return nil } // the service has made the stream
	if api != nil {
		ce = config.Remote{Client: *api}
	} else {
		nc, err := natsconn.Connect(*natsURL)
		if err != nil {
			return fmt.Errorf("nats: %w", err)
		}
		defer nc.Close()
		js, err := jetstream.New(nc)
		if err != nil {
			return err
		}
		direct := config.Env{JS: js, Project: *project, Env: *env, Replicas: *replicas}
		ce, create = direct, direct.Create
	}
	if *dryRun {
		raw, err := fileOrStdin(pos[2], stdin)
		if err != nil {
			return err
		}
		diff, err := ce.DryRun(ctx, pos[1], raw)
		if err != nil {
			return err
		}
		_, err = io.WriteString(stdout, diff)
		return err
	}
	if pos[0] == "diff" {
		return diffConfig(ctx, stdout, ce, pos[1], pos[2:], *asJSON)
	}
	if err := create(ctx); err != nil {
		return fmt.Errorf("config stream: %w", err)
	}
	origin := event.Origin{Source: fmt.Sprintf("//flyerbase/projects/%s/envs/%s/cli", *project, *env),
		AuthType: event.AuthSystem, AuthID: "flyerbase-cli", Sensitivity: event.Internal, Operator: operatorName()}
	set := pos[1]

	printRev := func(r *config.Revision, what string) error {
		if *asJSON {
			return json.NewEncoder(stdout).Encode(r.Updated)
		}
		changed := strings.Join(r.Changed, ", ")
		if changed == "" {
			changed = "nothing"
		}
		_, err := fmt.Fprintf(stdout, "%s %s revision %s (was %s), changed: %s\n", what, set, r.Revision, orNone(r.PreviousRevision), changed)
		return err
	}

	switch pos[0] {
	case "publish":
		raw, err := fileOrStdin(pos[2], stdin)
		if err != nil {
			return err
		}
		r, err := ce.Publish(ctx, set, raw, origin)
		if err != nil {
			return err
		}
		if r == nil {
			_, err = fmt.Fprintf(stdout, "%s is unchanged\n", set)
			return err
		}
		return printRev(r, "published")
	case "rollback":
		r, err := ce.Rollback(ctx, set, pos[2], origin)
		if err != nil {
			return err
		}
		if r == nil {
			_, err = fmt.Fprintf(stdout, "%s is already at revision %s\n", set, pos[2])
			return err
		}
		return printRev(r, "rolled back")
	case "get":
		r, err := ce.Current(ctx, set)
		if err != nil {
			return err
		}
		if *asJSON {
			return json.NewEncoder(stdout).Encode(r.Updated)
		}
		var v any
		_ = json.Unmarshal(r.Flags, &v)
		out, _ := json.MarshalIndent(v, "", "  ")
		_, err = fmt.Fprintf(stdout, "%s\n", out)
		return err
	default: // history
		hist, err := ce.History(ctx, set)
		if err != nil {
			return err
		}
		if *asJSON {
			out := make([]config.Updated, len(hist))
			for i, h := range hist {
				out[i] = h.Updated
			}
			return json.NewEncoder(stdout).Encode(out)
		}
		tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "SEQ\tREVISION\tTIME\tBY\tCHANGED")
		for _, h := range hist {
			by := h.Event.AuthID
			if h.RolledBackTo != "" {
				by += " (rollback)"
			}
			_, _ = fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\n", h.Sequence, h.Revision, h.Event.Time.Format(time.RFC3339), by, strings.Join(h.Changed, ","))
		}
		return tw.Flush()
	}
}

// diffConfig prints what changes from one of these revisions to the other, or
// from the one published now to the only one of them.
func diffConfig(ctx context.Context, w io.Writer, e flagSets, set string, revisions []string, asJSON bool) error {
	d, err := e.Diff(ctx, set, revisions...)
	if err != nil {
		return err
	}
	if asJSON {
		return dataPrint(w, d, "")
	}
	_, err = fmt.Fprint(w, d)
	return err
}

// importConfigFile prints a Remote Config template as a flag set, and on
// stderr what has no counterpart there.
func importConfigFile(file string, stdin io.Reader, stdout, stderr io.Writer) error {
	raw, err := fileOrStdin(file, stdin)
	if err != nil {
		return err
	}
	set, lost, err := config.FromRemoteConfig(raw)
	if err != nil {
		return err
	}
	for _, line := range lost {
		_, _ = fmt.Fprintln(stderr, "flyerbase config:", line)
	}
	enc := json.NewEncoder(stdout)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(set)
}

// checkConfigFile validates a flag set locally and prints any mistakes found.
func checkConfigFile(file string, stdin io.Reader, stdout io.Writer, asJSON bool) error {
	raw, err := fileOrStdin(file, stdin)
	if err != nil {
		return err
	}
	rep, err := config.Check(raw)
	if err != nil {
		return err
	}
	if asJSON {
		if err := rep.WriteJSON(stdout); err != nil {
			return err
		}
	} else {
		if err := rep.WriteText(stdout); err != nil {
			return err
		}
	}
	if len(rep.Mistakes) > 0 {
		return fmt.Errorf("%w: %d mistake(s)", config.ErrInvalid, len(rep.Mistakes))
	}
	return nil
}

// fileOrStdin reads a file, or stdin for "-".
func fileOrStdin(file string, stdin io.Reader) ([]byte, error) {
	if file == "-" {
		return io.ReadAll(stdin)
	}
	return os.ReadFile(file)
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}
