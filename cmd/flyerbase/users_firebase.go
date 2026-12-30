package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/auth"
)

// firebaseBack is `flyerbase users export -firebase-project`: the users for the
// way back to Firebase Authentication.
type firebaseBack struct {
	project, users     string
	realm              auth.Realm
	client, secretFile string
	asJSON             bool
}

func (b *firebaseBack) check(given []string) error {
	if b.project == "" {
		for _, f := range []string{"firebase-users", "realm", "realm-provider", "realm-client", "realm-secret-file", "json"} {
			if slices.Contains(given, f) {
				return fmt.Errorf("-%s goes with export only for -firebase-project", f)
			}
		}
		return nil
	}
	if b.users == "" {
		return errors.New("-firebase-project needs -firebase-users with the project's own export of now: " +
			"an import into Firebase replaces people as a whole, and without it they would lose their passwords")
	}
	if b.realm.Issuer == "" {
		if len(b.realm.Aliases) > 0 || b.client != "" || b.secretFile != "" {
			return errors.New("-realm-provider, -realm-client and -realm-secret-file go with -realm only")
		}
		return nil
	}
	if b.client == "" || b.secretFile == "" {
		return errors.New("-realm needs -realm-client and -realm-secret-file, to read the providers that people use there")
	}
	return b.realm.Check()
}

func (b *firebaseBack) run(dir *auth.Directory, file string, stdout io.Writer) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	if file == "-" {
		return errors.New("with -firebase-project the export goes to a file: the report is on the standard output")
	}
	old, err := os.Open(b.users)
	if err != nil {
		return err
	}
	defer func() { _ = old.Close() }()
	way := auth.FirebaseWay{Old: old, Aliases: b.realm.Aliases}
	if b.realm.Issuer != "" {
		secret, err := os.ReadFile(b.secretFile)
		if err != nil {
			return err
		}
		way.Realm = &auth.KeycloakAdmin{Issuer: b.realm.Issuer, ClientID: b.client, ClientSecret: strings.TrimSpace(string(secret))}
	}
	var rep *auth.FirebaseReport
	if err := writeWhole(file, func(w io.Writer) (err error) {
		rep, err = dir.ExportFirebase(ctx, w, way)
		return err
	}); err != nil {
		return err
	}
	if b.asJSON {
		err = json.NewEncoder(stdout).Encode(rep)
	} else {
		err = printFirebase(stdout, rep)
	}
	if err == nil && len(rep.Refused) > 0 {
		err = fmt.Errorf("%d users aren't in the file", len(rep.Refused))
	}
	return err
}

func printFirebase(w io.Writer, rep *auth.FirebaseReport) error {
	var b strings.Builder
	fmt.Fprintf(&b, "for Firebase to import: %d (%d are the same there)\n", rep.Users, rep.Unchanged)
	list := func(what string, uids []string) {
		if len(uids) == 0 {
			return
		}
		fmt.Fprintf(&b, "%s: %d\n", what, len(uids))
		for _, uid := range uids {
			fmt.Fprintf(&b, "  %s\n", plain(uid))
		}
	}
	if rep.Passwords > 0 {
		fmt.Fprintf(&b, "of them keep their Firebase password: %d\n", rep.Passwords)
	}
	list("of them need a new password, or a link by email", rep.NewPassword)
	list("of them have no way to sign in to Firebase", rep.NoWayIn)
	for _, id := range slices.Sorted(maps.Keys(rep.LeftOut)) {
		list("accounts left out, "+plain(id), rep.LeftOut[id])
	}
	list("deleted here, delete them in Firebase too", rep.Deleted)
	if rep.OnlyInFirebase > 0 {
		fmt.Fprintf(&b, "only in Firebase: %d\n", rep.OnlyInFirebase)
	}
	for _, c := range rep.Refused {
		fmt.Fprintf(&b, "  not in the file %s: %s\n", plain(c.UID), c.Reason)
	}
	_, err := io.WriteString(w, b.String())
	return err
}
