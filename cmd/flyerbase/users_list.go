package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/auth"
)

const (
	// peopleShown is how many people a list shows without -limit.
	peopleShown = 100
	// widestColumn is how far a list goes to line up its columns, so that one
	// very long address doesn't push all the others apart.
	widestColumn = 48
)

// peopleList is what flyerbase users list is asked for.
type peopleList struct {
	role, after            string
	blocked, count, asJSON bool
	limit                  int
}

// check refuses what makes no sense. given are the flags that were given.
func (l *peopleList) check(given []string) error {
	switch {
	case l.role == "" && slices.Contains(given, "role"):
		return errors.New("-role can't be empty")
	case l.after == "" && slices.Contains(given, "after"):
		return errors.New("-after can't be empty")
	case l.limit < 1:
		return errors.New("-limit must be 1 or more")
	case !l.count:
		return nil
	case l.asJSON:
		return errors.New("-count prints just a number, so it doesn't go with -json")
	}
	for _, name := range []string{"limit", "after"} {
		if slices.Contains(given, name) {
			return fmt.Errorf("-count counts all of them, so it doesn't go with -%s", name)
		}
	}
	return nil
}

func (l *peopleList) wants(p auth.Person) bool {
	return (l.role == "" || slices.Contains(p.Roles, l.role)) && (p.Disabled || !l.blocked) && p.UID > l.after
}

// run is flyerbase users list. Only people go to stdout. What there is to say
// beside them goes to the error output.
func (l *peopleList) run(dir *auth.Directory, stdout io.Writer) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	people, err := dir.People(ctx, l.wants)
	if errors.Is(err, jetstream.ErrStreamNotFound) {
		return fmt.Errorf("%w (start the Auth API for this environment first)", err)
	}
	if err != nil { // it can have a part of what somebody wrote in it
		return errors.New(plain(err.Error()))
	}
	if l.count {
		_, err := fmt.Fprintln(stdout, len(people))
		return err
	}
	more := len(people) > l.limit
	if more {
		people = people[:l.limit]
	}
	out := bufio.NewWriter(stdout)
	if l.asJSON {
		err = peopleJSON(out, people)
	} else {
		err = peopleLines(out, people)
	}
	if err == nil {
		err = out.Flush()
	}
	if err != nil {
		return err
	}
	var said string
	switch {
	case len(people) == 0:
		said = "no people"
	case more:
		said = "there are more: go on with -after " + plain(people[len(people)-1].UID)
	default:
		return nil
	}
	// Without these words a page looks like the whole list.
	if _, err := fmt.Fprintln(os.Stderr, said); err != nil {
		return fmt.Errorf("%s, but the error output can't be written to: %w", said, err)
	}
	return nil
}

// peopleLines prints a line for each of people: the id, the address, the roles
// and whether they are blocked.
func peopleLines(w io.Writer, people []auth.Person) error {
	var width [3]int
	rows := make([][3]string, len(people))
	for i, p := range people {
		rows[i] = [3]string{plain(p.UID), plain(p.Email), plainList(p.Roles)}
		for c, s := range rows[i] {
			if s == "" {
				rows[i][c] = "-"
			}
			width[c] = max(width[c], min(utf8.RuneCountInString(rows[i][c]), widestColumn))
		}
	}
	for i, p := range people {
		blocked := "-"
		if p.Disabled {
			blocked = "blocked"
		}
		var b strings.Builder
		for c, s := range rows[i] {
			b.WriteString(s)
			b.WriteString(strings.Repeat(" ", max(width[c]-utf8.RuneCountInString(s), 0)+2))
		}
		if _, err := io.WriteString(w, b.String()+blocked+"\n"); err != nil {
			return err
		}
	}
	return nil
}

// peopleJSON prints an object for each of people, one per line.
func peopleJSON(w io.Writer, people []auth.Person) error {
	for _, p := range people {
		if p.Roles == nil {
			p.Roles = []string{} // not null
		}
		var b strings.Builder
		enc := json.NewEncoder(&b)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(struct {
			ID      string   `json:"id"`
			Email   string   `json:"email"`
			Roles   []string `json:"roles"`
			Blocked bool     `json:"blocked"`
		}{p.UID, p.Email, p.Roles, p.Disabled}); err != nil {
			return err
		}
		// Such characters are only ever inside a text, where JSON spells them
		// in the same way.
		if _, err := io.WriteString(w, plain(strings.TrimSuffix(b.String(), "\n"))+"\n"); err != nil {
			return err
		}
	}
	return nil
}
