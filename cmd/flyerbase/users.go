package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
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

  list                    print the people who are here, one per line, in the
                          order of their ids: the id, the email address, the
                          roles, and "blocked" for those who are
  show <who>              print who somebody is, their roles and if they are blocked
  disable <who>           block somebody: they can't sign in, and their tokens
                          stop working within seconds
  enable <who>            let them back in
  roles <who> <role>...   set exactly these roles, and keep everything else
  roles <who> -none       take all roles away
  import <file|->         import users from 'firebase auth:export --format=json'
                          with their uids, emails, provider links and custom claims,
                          or from the file of an export
  export <file|->         write every user to a file, for a backup: import brings
                          them back, also into an empty environment. With
                          -firebase-project, a file for 'firebase auth:import'

<who> is a user's id, or their email address in any case. If several users
have the address, the command lists their ids and changes nobody.

Flags: -nats URL -project P -env E

For list: -role ROLE shows only people with this role, -blocked only those who
are blocked. -limit N shows at most N (100 without it) and says if there are more,
and -after ID goes on behind this id. -count prints only how many there are, and
-json prints an object per person.

For import: -firebase-project ID (for a file from Firebase) -dry-run -json -keep-access. Re-running updates users
instead of duplicating them, and merges users who already signed in through a
preserveSubject upstream. Password hashes are left out, but for -realm-passwords.
Whoever was deleted here is left out, whatever the export says: an import never
brings anybody back. It names them and goes on with the rest.
With -realm https://HOST/realms/REALM the users keep their uids when that Keycloak
realm signs them in: -realm-provider google.com=google names a provider's alias
there (repeat it), and -realm-users FILE is written for the realm to load after
the import. It says who can't get in there. With -realm-passwords the file also has
their Firebase password hashes, so that they keep their passwords.
It says whose access it changes: who gets blocked or let back in, and whose
roles or other claims become different. With -keep-access, people who are here
already keep theirs as it is.

For export: -firebase-project ID writes who is new to that project, or differs
there, for the way back to Firebase. It needs -firebase-users FILE, the project's own
export of now, which has what isn't here, such as the password hashes. With -realm
https://HOST/realms/REALM, -realm-provider google.com=google, -realm-client ID and
-realm-secret-file FILE it asks that Keycloak realm which providers people use there.
It says who needs a new password, and who was left out and why. -json prints that.

The commands write auth.v1.userCreated / userUpdated events to
FB_{P}_{E}_AUTH, which the Auth API must have created.`

// usersFlagsOf says which commands a flag is for. The others are for all of
// them.
var usersFlagsOf = map[string][]string{
	"firebase-project": {"import", "export"}, "dry-run": {"import"}, "keep-access": {"import"}, "json": {"import", "list", "export"},
	"firebase-users": {"export"}, "realm-client": {"export"}, "realm-secret-file": {"export"},
	"realm": {"import", "export"}, "realm-provider": {"import", "export"}, "realm-users": {"import"}, "realm-passwords": {"import"},
	"role": {"list"}, "blocked": {"list"}, "limit": {"list"}, "after": {"list"}, "count": {"list"},
}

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
	realm := auth.Realm{Aliases: map[string]string{}}
	fs.StringVar(&realm.Issuer, "realm", "", "with import: the Keycloak realm that signs these users in from now on, https://{host}/realms/{realm}: they keep their uid there")
	fs.Func("realm-provider", "with -realm: a Firebase provider and its alias in the realm, such as google.com=google; repeat it", func(v string) error {
		id, alias, ok := strings.Cut(v, "=")
		if !ok {
			return errors.New("want {firebase provider}={alias}")
		}
		realm.Aliases[id] = alias
		return nil
	})
	realmUsers := fs.String("realm-users", "", "with -realm: write the users to this file, for Keycloak's partial import")
	fs.BoolVar(&realm.Passwords, "realm-passwords", false, "with -realm: put the Firebase password hashes into that file, for the Auth API to check at the first sign-in")
	var back firebaseBack
	fs.StringVar(&back.users, "firebase-users", "", "with export: the Firebase project's own export of now")
	fs.StringVar(&back.client, "realm-client", "", "with export and -realm: the client that may read the realm's users")
	fs.StringVar(&back.secretFile, "realm-secret-file", "", "with export and -realm: the file with that client's secret")
	none := fs.Bool("none", false, "with roles: take all roles away")
	var list peopleList
	fs.StringVar(&list.role, "role", "", "with list: show only people with this role")
	fs.BoolVar(&list.blocked, "blocked", false, "with list: show only people who are blocked")
	fs.IntVar(&list.limit, "limit", peopleShown, "with list: show at most this many people")
	fs.StringVar(&list.after, "after", "", "with list: show only people whose id comes behind this one")
	fs.BoolVar(&list.count, "count", false, "with list: print only how many people there are")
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
	listing := len(pos) == 1 && pos[0] == "list"
	if !listing && (len(pos) < 2 || !people && pos[0] != "import" && pos[0] != "export" || len(pos) > 2 && pos[0] != "roles") {
		fs.Usage()
		return errors.New("missing or wrong arguments")
	}
	if *none && pos[0] != "roles" {
		return errors.New("-none goes with roles only")
	}
	var given []string
	fs.Visit(func(f *flag.Flag) { given = append(given, f.Name) })
	for _, name := range given {
		if of, ok := usersFlagsOf[name]; ok && !slices.Contains(of, pos[0]) {
			return fmt.Errorf("-%s goes with %s only", name, strings.Join(of, " and "))
		}
	}
	if listing {
		list.asJSON = *asJSON
		if err := list.check(given); err != nil {
			return err
		}
		dir, done, err := userDirectory(*natsURL, *project, *env)
		if err != nil {
			return err
		}
		defer done()
		return list.run(dir, stdout)
	}
	if people {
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
	if pos[0] == "export" {
		back.project, back.realm, back.asJSON = *fbProject, realm, *asJSON
		if err := back.check(given); err != nil {
			return err
		}
		dir, done, err := userDirectory(*natsURL, *project, *env)
		if err != nil {
			return err
		}
		defer done()
		if back.project != "" {
			return back.run(dir, pos[1], stdout)
		}
		return exportUsers(dir, pos[1], stdout)
	}
	if realm.Issuer != "" {
		if err := realm.Check(); err != nil {
			return err
		}
		if *realmUsers == "" && !*dryRun {
			return errors.New("-realm needs -realm-users: without these users in the realm, whoever signs in there is somebody new")
		}
	} else if *realmUsers != "" || len(realm.Aliases) > 0 || realm.Passwords {
		return errors.New("-realm-users, -realm-provider and -realm-passwords go with -realm only")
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
	users, rep, err := parseUsers(in, *fbProject, realm.Issuer != "")
	if err != nil {
		return err
	}
	if realm.Issuer != "" {
		rep.Realm = realm.Link(users)
	}
	if !realm.Passwords {
		rep.PasswordHashesUnusable = nil // of no interest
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
	rep, err = dir.ImportWith(ctx, users, auth.ImportOptions{DryRun: *dryRun, KeepAccess: *keepAccess}, rep, usersOrigin())
	if err == nil && realm.Issuer != "" && *dryRun {
		err = realm.WriteUsers(io.Discard, users, rep) // for the count
	} else if err == nil && realm.Issuer != "" {
		err = writeRealmUsers(*realmUsers, realm, users, rep)
	}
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

// parseUsers reads the users of an import: those of an export of our own, or
// of a Firebase project's.
func parseUsers(in io.Reader, fbProject string, toRealm bool) ([]auth.ImportUser, *auth.ImportReport, error) {
	r := bufio.NewReader(in)
	if !auth.IsExport(r) {
		if fbProject == "" {
			return nil, nil, errors.New("-firebase-project is required")
		}
		return auth.ParseFirebaseExport(r, fbProject)
	}
	if fbProject != "" || toRealm {
		return nil, nil, errors.New("-firebase-project and -realm are for a file from Firebase, and this one is from 'flyerbase users export'")
	}
	users, err := auth.ParseExport(r)
	return users, &auth.ImportReport{}, err
}

// exportUsers writes everybody to file, which only its owner can read.
func exportUsers(dir *auth.Directory, file string, stdout io.Writer) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	if file == "-" {
		_, err := dir.Export(ctx, stdout)
		return err
	}
	var n int
	err := writeWhole(file, func(w io.Writer) (err error) {
		n, err = dir.Export(ctx, w)
		return err
	})
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "exported: %d\n", n)
	return err
}

// writeWhole makes a file that only its owner can read. It appears once it is
// whole.
func writeWhole(file string, write func(io.Writer) error) error {
	f, err := os.CreateTemp(filepath.Dir(file), ".users-*") // 0600
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	err = write(f)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(f.Name(), file)
	}
	return err
}

// writeRealmUsers writes the file for the realm. It has addresses in it, so
// only its owner can read it.
func writeRealmUsers(file string, realm auth.Realm, users []auth.ImportUser, rep *auth.ImportReport) error {
	var b bytes.Buffer
	if err := realm.WriteUsers(&b, users, rep); err != nil {
		return err
	}
	if err := os.WriteFile(file, b.Bytes(), 0o600); err != nil {
		return fmt.Errorf("the users are imported, but the file for the realm isn't written; run the import again: %w", err)
	}
	return nil
}

// usersOrigin is who the events of these commands are by.
func usersOrigin() event.Origin {
	return event.Origin{AuthType: event.AuthSystem, AuthID: "flyerbase-cli", Sensitivity: event.Internal, Operator: operatorName()}
}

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
	if rep.PasswordHashesSkipped > 0 && rep.Realm == nil {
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
	if r := rep.Realm; r != nil {
		_, _ = fmt.Fprintf(w, "for the realm to load: %d\n", r.Users)
		if r.Passwords > 0 {
			_, _ = fmt.Fprintf(w, "of them keep their Firebase password: %d\n", r.Passwords)
		}
		if r.NewPassword > 0 && r.Passwords == 0 {
			_, _ = fmt.Fprintf(w, "of them need a new password: %d (the realm gets no password hashes)\n", r.NewPassword)
		} else if r.NewPassword > 0 {
			_, _ = fmt.Fprintf(w, "of them need a new password: %d\n", r.NewPassword)
		}
		for _, why := range slices.Sorted(maps.Keys(rep.PasswordHashesUnusable)) {
			uids := rep.PasswordHashesUnusable[why]
			_, _ = fmt.Fprintf(w, "password hashes that can't be used: %d (%s)\n", len(uids), why)
			for _, uid := range uids {
				_, _ = fmt.Fprintf(w, "  %s\n", plain(uid))
			}
		}
		for _, id := range slices.Sorted(maps.Keys(r.LeftOut)) {
			_, _ = fmt.Fprintf(w, "can't use %s in the realm: %d\n", plain(id), len(r.LeftOut[id]))
			for _, uid := range r.LeftOut[id] {
				_, _ = fmt.Fprintf(w, "  %s\n", plain(uid))
			}
		}
		if len(r.NoWayIn) > 0 {
			_, _ = fmt.Fprintf(w, "no way into the realm: %d (no email address, and no provider that it has)\n", len(r.NoWayIn))
		}
		for _, uid := range r.NoWayIn {
			_, _ = fmt.Fprintf(w, "  %s\n", plain(uid))
		}
	}
	return err
}
