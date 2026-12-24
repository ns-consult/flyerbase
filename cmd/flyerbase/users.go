package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/natsconn"
)

const usersUsage = `usage: flyerbase users [flags] import <file|->

  import <file|->   import users from 'firebase auth:export --format=json'
                    with their uids, emails, provider links and custom claims

Re-running updates users instead of duplicating them, and merges users who
already signed in through a preserveSubject upstream. Password hashes are
not imported. Writes auth.v1.userCreated / userUpdated events to
FB_{P}_{E}_AUTH, which the Auth API must have created.
Flags: -nats URL -project P -env E -firebase-project ID -dry-run -json`

func usersCmd(args []string, stdin io.Reader, stdout io.Writer) error {
	fs := flag.NewFlagSet("users", flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprintln(os.Stderr, usersUsage) }
	natsURL := fs.String("nats", envOr("FLYERBASE_NATS_URL", nats.DefaultURL), "NATS URL")
	project := fs.String("project", "demo", "project")
	env := fs.String("env", "dev", "environment")
	fbProject := fs.String("firebase-project", "", "Firebase project id: users are linked to https://securetoken.google.com/{id}")
	dryRun := fs.Bool("dry-run", false, "report what would change, write nothing")
	asJSON := fs.Bool("json", false, "print the report as JSON")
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
	if len(pos) != 2 || pos[0] != "import" {
		fs.Usage()
		return errors.New("missing or wrong arguments")
	}
	if *fbProject == "" {
		return errors.New("-firebase-project is required")
	}
	in := stdin
	if pos[1] != "-" {
		f, err := os.Open(pos[1])
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		in = f
	}
	users, rep, err := auth.ParseFirebaseExport(in, *fbProject)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	nc, err := natsconn.Connect(*natsURL)
	if err != nil {
		return fmt.Errorf("nats: %w", err)
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		return err
	}
	dir := &auth.Directory{JS: js, Project: *project, Env: *env, Source: "//auth/" + *project + "/" + *env}
	if _, err := js.Stream(ctx, dir.Stream()); err != nil {
		return fmt.Errorf("stream %s: %w (start the Auth API for this environment first)", dir.Stream(), err)
	}
	origin := event.Origin{AuthType: event.AuthSystem, AuthID: "flyerbase-cli", Sensitivity: event.Internal}
	rep, err = dir.Import(ctx, users, *dryRun, rep, origin)
	if rep != nil {
		if perr := printImport(stdout, rep, *asJSON); perr != nil && err == nil {
			err = perr
		}
	}
	if err == nil && len(rep.Conflicts) > 0 {
		err = fmt.Errorf("%d users skipped as conflicts", len(rep.Conflicts))
	}
	return err
}

func printImport(w io.Writer, rep *auth.ImportReport, asJSON bool) error {
	if asJSON {
		return json.NewEncoder(w).Encode(rep)
	}
	verb := "imported"
	if rep.DryRun {
		verb = "would import"
	}
	_, err := fmt.Fprintf(w, "%s: %d created, %d updated, %d unchanged, %d conflicts\n",
		verb, len(rep.Created), len(rep.Updated), rep.Unchanged, len(rep.Conflicts))
	for _, c := range rep.Conflicts {
		_, _ = fmt.Fprintf(w, "  conflict %s: %s\n", c.UID, c.Reason)
	}
	if rep.PasswordHashesSkipped > 0 {
		_, _ = fmt.Fprintf(w, "password hashes not imported: %d (these users keep signing in through Firebase)\n", rep.PasswordHashesSkipped)
	}
	ids := make([]string, 0, len(rep.ProvidersSkipped))
	for id := range rep.ProvidersSkipped {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		_, _ = fmt.Fprintf(w, "provider links not imported: %s %d\n", id, rep.ProvidersSkipped[id])
	}
	return err
}
