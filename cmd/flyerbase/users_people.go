package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/ns-consult/flyerbase/internal/auth"
)

// signInNames are the providers that people know by name.
var signInNames = map[string]string{
	"https://accounts.google.com": "Google",
	"https://appleid.apple.com":   "Apple",
}

// checkPeopleArgs refuses what could be a slip: a command, who it is about,
// and for roles the roles.
func checkPeopleArgs(pos []string, none bool) error {
	if pos[1] == "" {
		return errors.New("say who, by id or email address")
	}
	if pos[0] != "roles" {
		return nil
	}
	switch roles := pos[2:]; {
	case none && len(roles) > 0:
		return errors.New("name roles or give -none, not both")
	case !none && len(roles) == 0:
		return errors.New("name the roles to set, or give -none to take all away")
	case slices.Contains(roles, ""):
		return errors.New("a role can't be empty")
	}
	return nil
}

// peopleCmd is flyerbase users show, disable, enable and roles.
func peopleCmd(dir *auth.Directory, command, who string, roles []string, stdout io.Writer) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	var u *auth.User
	var changed bool
	var err error
	switch command {
	case "show":
		u, err = dir.Find(ctx, who)
	case "roles":
		u, changed, err = dir.ReplaceRoles(ctx, who, roles, usersOrigin())
	default:
		u, changed, err = dir.Block(ctx, who, command == "disable", usersOrigin())
	}
	var several *auth.SeveralError
	switch {
	case errors.Is(err, auth.ErrNotFound):
		return fmt.Errorf("no user %s", plain(who))
	case errors.As(err, &several):
		ids := make([]string, len(several.UIDs))
		for i, id := range several.UIDs {
			ids[i] = plain(id)
		}
		return fmt.Errorf("%d users have the address %s, so name one by id: %s", len(ids), plain(who), strings.Join(ids, ", "))
	case err != nil: // it can have who in it
		return errors.New(plain(err.Error()))
	}
	if command == "show" {
		return showPerson(stdout, u)
	}
	state := "is not blocked any more"
	switch {
	case command == "roles" && len(u.Roles) == 0:
		state = "has no roles"
	case command == "roles":
		state = "has the roles " + plainList(slices.Compact(slices.Sorted(slices.Values(u.Roles))))
	case u.Disabled:
		state = "is blocked"
	case !changed:
		state = "isn't blocked"
	}
	if !changed {
		state += ": nothing changed"
	}
	_, err = fmt.Fprintf(stdout, "%s %s\n", plain(u.UID), state)
	return err
}

func showPerson(w io.Writer, u *auth.User) error {
	providers := make([]string, len(u.Providers))
	for i, p := range u.Providers {
		providers[i] = p.Issuer
		if name, ok := signInNames[p.Issuer]; ok {
			providers[i] = name
		}
	}
	blocked, since := "no", ""
	if u.Disabled {
		blocked = "yes"
	}
	if !u.CreatedAt.IsZero() {
		since = u.CreatedAt.UTC().Format(time.RFC3339)
	}
	var b strings.Builder
	for _, l := range [][2]string{
		{"id", plain(u.UID)}, {"name", plain(u.DisplayName)}, {"email", plain(u.Email)},
		{"sign-in", plainList(providers)}, {"roles", plainList(slices.Sorted(slices.Values(u.Roles)))},
		{"blocked", blocked}, {"since", since},
	} {
		if l[1] == "" {
			l[1] = "-"
		}
		fmt.Fprintf(&b, "%-8s %s\n", l[0], l[1])
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func plainList(list []string) string {
	out := make([]string, len(list))
	for i, s := range list {
		out[i] = plain(s)
	}
	return strings.Join(out, ", ")
}

// plain spells the characters that would steer a terminal, or turn a line's
// text around, as JSON does. People choose their names themselves.
func plain(s string) string {
	var b strings.Builder
	for _, r := range s {
		if unicode.IsControl(r) || unicode.In(r, unicode.Bidi_Control, unicode.Zl, unicode.Zp) {
			fmt.Fprintf(&b, `\u%04x`, r)
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}
