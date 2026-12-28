package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/natsconn"
)

const usersUsage = `usage: flyerbase users [flags] <command>

  show <who>              print who somebody is, their roles and if they are blocked
  disable <who>           block somebody: they can't sign in, and their tokens
                          stop working within seconds
  enable <who>            let them back in
  roles <who> <role>...   set exactly these roles, and keep everything else
  roles <who> -none       take all roles away
  import <file|->         import users from 'firebase auth:export --format=json'
                          with their uids, emails, provider links and custom claims

<who> is a user's id, or their email address in any case. If several users
have the address, the command lists their ids and changes nobody.

Flags: -nats URL -project P -env E

For import: -firebase-project ID -dry-run -json -keep-access. Re-running updates users
instead of duplicating them, and merges users who already signed in through a
preserveSubject upstream. Password hashes are not imported.
Whoever was deleted here is left out, whatever the export says: an import never
brings anybody back. It names them and goes on with the rest.
It says whose access it changes: who gets blocked or let back in, and whose
roles or other claims become different. With -keep-access, people who are here
already keep theirs as it is.

The commands write auth.v1.userCreated / userUpdated events to
FB_{P}_{E}_AUTH, which the Auth API must have created.`

func usersCmd(args []string, stdin io.Reader, stdout io.Writer) error {
	fs := flag.NewFlagSet("users", flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprintln(os.Stderr, usersUsage) }
	natsURL := fs.String("nats", envOr("FLYERBASE_NATS_URL", nats.DefaultURL), "NATS URL")
	project := fs.String("project", "demo", "project")
	env := fs.String("env", "dev", "environment")
	fbProject := fs.String("firebase-project", "", "Firebase project id: users are linked to https://securetoken.google.com/{id}")
	dryRun := fs.Bool("dry-run", false, "report what would change, write nothing")
	asJSON := fs.Bool("json", false, "print the report as JSON")
	keepAccess := fs.Bool("keep-access", false, "with import: leave blocks, roles and claims of people who are here already")
	none := fs.Bool("none", false, "with roles: take all roles away")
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
	people := len(pos) > 0 && slices.Contains([]string{"show", "disable", "enable", "roles"}, pos[0])
	if len(pos) < 2 || !people && pos[0] != "import" || len(pos) > 2 && pos[0] != "roles" {
		fs.Usage()
		return errors.New("missing or wrong arguments")
	}
	if *none && pos[0] != "roles" {
		return errors.New("-none goes with roles only")
	}
	if people {
		var wrong error
		fs.Visit(func(f *flag.Flag) {
			if f.Name == "firebase-project" || f.Name == "dry-run" || f.Name == "json" || f.Name == "keep-access" {
				wrong = fmt.Errorf("-%s goes with import only", f.Name)
			}
		})
		if wrong != nil {
			return wrong
		}
		if err := checkPeopleArgs(pos, *none); err != nil {
			return err
		}
		dir, done, err := userDirectory(*natsURL, *project, *env)
		if err != nil {
			return err
		}
		defer done()
		return peopleCmd(dir, pos[0], pos[1], pos[2:], stdout)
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
	dir, done, err := userDirectory(*natsURL, *project, *env)
	if err != nil {
		return err
	}
	defer done()
	if _, err := dir.JS.Stream(ctx, dir.Stream()); err != nil {
		return fmt.Errorf("stream %s: %w (start the Auth API for this environment first)", dir.Stream(), err)
	}
	rep, err = dir.ImportWith(ctx, users, auth.ImportOptions{DryRun: *dryRun, KeepAccess: *keepAccess}, rep, usersOrigin)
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

// usersOrigin is who the events of these commands are by.
var usersOrigin = event.Origin{AuthType: event.AuthSystem, AuthID: "flyerbase-cli", Sensitivity: event.Internal}

// userDirectory connects to an environment's users. done ends the connection.
func userDirectory(natsURL, project, env string) (dir *auth.Directory, done func(), err error) {
	nc, err := natsconn.Connect(natsURL)
	if err != nil {
		return nil, nil, fmt.Errorf("nats: %w", err)
	}
	js, err := jetstream.New(nc)
	if err != nil {
		nc.Close()
		return nil, nil, err
	}
	return &auth.Directory{JS: js, Project: project, Env: env, Source: "//auth/" + project + "/" + env}, nc.Close, nil
}

// accessLine says what an import changes about somebody's access.
func accessLine(a auth.AccessChange) string {
	var parts []string
	if a.Disabled != nil {
		parts = append(parts, map[bool]string{true: "blocked", false: "let back in"}[*a.Disabled])
	}
	if a.Roles != nil {
		list := func(roles []string) string {
			if len(roles) == 0 {
				return "none"
			}
			return plainList(roles)
		}
		parts = append(parts, "roles "+list(a.Roles.From)+" -> "+list(a.Roles.To))
	}
	if a.Claims {
		parts = append(parts, "other claims")
	}
	return strings.Join(parts, "; ")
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
	for _, a := range rep.Access {
		_, _ = fmt.Fprintf(w, "  access %s: %s\n", plain(a.UID), accessLine(a))
	}
	for _, c := range rep.Conflicts {
		_, _ = fmt.Fprintf(w, "  conflict %s: %s\n", c.UID, c.Reason)
	}
	if len(rep.Deleted) > 0 {
		_, _ = fmt.Fprintf(w, "deleted people not imported: %d (an import never brings anybody back)\n", len(rep.Deleted))
	}
	for _, uid := range rep.Deleted {
		_, _ = fmt.Fprintf(w, "  deleted %s\n", plain(uid))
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
