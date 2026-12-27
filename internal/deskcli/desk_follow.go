package deskcli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/desk"
	"github.com/ns-consult/flyerbase/sdk/go/flyerbase"
)

// follow prints each move of a problem's tasks as the desk's live feed has
// it, from where st, just printed, says they stand, until ctx ends, and what
// the agents and the checker start on. With asJSON it prints the whole feed at
// first and after each change, one to a line.
func (d *deskCLI) follow(ctx context.Context, path, guest, problem string, st desk.Status, asJSON bool) error {
	if st.Live == "" {
		return errors.New("this desk has no live feed to follow: its operator turns it on with flyerbase-desk -realtime")
	}
	client, err := d.liveClient(path, guest)
	if err != nil {
		return err
	}
	l := client.Collection("feeds").Doc(problem).Listen(ctx)
	defer l.Close()
	if !asJSON {
		_, _ = fmt.Fprintln(d.stdout, "\nFollowing its tasks. Stop with Ctrl-C.")
	}
	shown := map[string]desk.FeedTask{}
	for _, ts := range st.Tasks {
		t := desk.FeedTask{State: ts.State, Approved: ts.Approved != nil, Held: ts.Held != "", Released: ts.Released != nil}
		t.Attention, t.Turn = ts.Needs()
		shown[ts.Task] = t
	}
	agents, checks := desk.FeedAgents(st.Agents), desk.ChecksOf(st.Checking, st.Checks)
	if agents == nil {
		agents = map[string]desk.FeedAgent{}
	}
	for first := true; ; first = false {
		v, err := l.Next(ctx)
		if ctx.Err() != nil {
			return nil // stopped by the person, not by a failure
		}
		if err != nil {
			return fmt.Errorf("follow the live feed: %w", err)
		}
		var f desk.Feed
		if len(v.Docs) > 0 {
			if err := v.Docs[0].DataTo(&f); err != nil {
				return fmt.Errorf("the live feed of %s: %w", problem, err)
			}
		}
		if asJSON {
			if err := json.NewEncoder(d.stdout).Encode(f); err != nil {
				return err
			}
			continue
		}
		since := time.Time{}
		if first {
			since = st.At // the feed trails the desk a little, so it may still say what came before
		}
		if err := d.printMoves(shown, f, since); err != nil {
			return err
		}
		if err := d.printAgents(agents, f, since); err != nil {
			return err
		}
		was := checks
		checks = desk.ChecksOf(f.Checking, f.Checks)
		for _, c := range checks {
			if slices.ContainsFunc(was, func(o desk.Checking) bool { return o.Task == c.Task && o.For == c.For && o.Since.Equal(c.Since) }) {
				continue
			}
			if _, err := fmt.Fprintln(d.stdout, startLine(c)); err != nil {
				return err
			}
		}
	}
}

// startLine says what the checker starts on: when, for which task, and in
// how many runs.
func startLine(c desk.Checking) string {
	what := "a hand-in"
	if c.For == desk.ForCard {
		what = fmt.Sprintf("its card, in %d %s", c.Steps, plural(c.Steps, "run", "runs"))
	}
	return c.Since.Local().Format(time.TimeOnly) + "  " + printable(c.Task, false) + "  the checker starts on " + what
}

// printMoves prints the tasks of f that don't stand as shown has them, the
// earliest move first, and brings shown up to date. It passes over what
// moved before since.
func (d *deskCLI) printMoves(shown map[string]desk.FeedTask, f desk.Feed, since time.Time) error {
	moved := slices.SortedStableFunc(maps.Keys(f.Tasks), func(a, b string) int {
		return cmp.Or(f.Tasks[a].At.Compare(f.Tasks[b].At), cmp.Compare(a, b))
	})
	for _, id := range moved {
		now, was := f.Tasks[id], shown[id]
		// One that waits no longer for somebody to write its tests has somebody
		// who does, which the agents' lines say, or a version that moved it.
		same := now.State == was.State && now.Approved == was.Approved && now.Held == was.Held && now.Released == was.Released && slices.Equal(now.Attention, was.Attention) &&
			(now.Turn == "" || now.Turn == was.Turn)
		if same && stoodSince(was, now) {
			shown[id] = now
			continue
		}
		if now.At.Before(since) {
			continue
		}
		shown[id] = now
		if _, err := fmt.Fprintln(d.stdout, moveLine(id, was, now, d.now())); err != nil {
			return err
		}
	}
	return nil
}

// stoodSince says that a task has stood where it stands since the same
// moment, as far as was says: the desk's status has no moment.
func stoodSince(was, now desk.FeedTask) bool {
	return was.At.IsZero() || now.At.Equal(was.At)
}

// moveLine says one task's move: when, where it stands now, where it stood
// before, who moved it, and whether it waits for an agent to write its tests or
// needs a person, and why. A task that only started or stopped needing one
// didn't move: that happened by seen, when the feed said it.
func moveLine(id string, was, now desk.FeedTask, seen time.Time) string {
	stands := func(t desk.FeedTask) string {
		switch {
		case t.Released:
			return "released"
		case t.Held:
			return "approved, but it doesn't go out yet"
		case t.Approved:
			return "approved for the main branch"
		}
		return stateWord(t.State)
	}
	line := printable(id, false) + "  " + stands(now)
	if was.State != "" && stands(was) != stands(now) {
		line += " (was " + stands(was) + ")"
	}
	at, moved := now.At, now.State != was.State || !stoodSince(was, now)
	if !moved || at.IsZero() {
		at = seen
	}
	if by := now.By; by != nil && moved {
		who := printable(by.Holder, false)
		switch {
		case by.Holder == desk.MovedByChecker:
			who = "the checker"
		case by.Holder == desk.MovedByRules:
			who = "the problem's rules"
		case by.Seat != "":
			who += " (" + printable(by.Seat, false) + ")"
		}
		line += ", by " + who
	}
	switch now.Turn {
	case desk.TurnWriter:
		line += "; waits for an agent to write its tests"
	case desk.TurnJudge:
		line += "; waits for an agent to judge its parts"
	}
	if len(now.Attention) > 0 {
		line += "; needs a person: " + printable(strings.Join(now.Attention, ", "), false)
	}
	return at.Local().Format(time.TimeOnly) + "  " + line
}

func stateWord(state string) string {
	return cmpOr(stateWords[state], printable(state, false))
}

// liveClient is a Flyerbase client for the desk's own address, which serves
// the live feeds as a realtime gateway does. It signs its requests as the
// agent, whose token it renews as needed, or not at all for a guest.
func (d *deskCLI) liveClient(path, guest string) (*flyerbase.Client, error) {
	calls := flyerbase.WithHTTPClient(&http.Client{Transport: &patientTransport{base: d.transport, sleep: d.sleep, left: maxSlowDown}})
	if guest != "" {
		endpoint, err := deskEndpoint(guest)
		if err != nil {
			return nil, err
		}
		return flyerbase.New(strings.TrimSuffix(endpoint, "/mcp"), nil, calls), nil
	}
	c, err := loadDeskConfig(path)
	if err == nil && c.Relayed {
		err = errRunHasTokens
	}
	if err != nil {
		return nil, err
	}
	return flyerbase.New(strings.TrimSuffix(c.Desk, "/mcp"), func(ctx context.Context) (string, error) {
		// From the file each time: another command may have renewed it since.
		c, err := loadDeskConfig(path)
		if err == nil {
			err = d.fresh(ctx, path, c, false)
		}
		if errors.Is(err, errDeskSignedOut) || errors.Is(err, errAuthRefused) {
			// Trying again won't help: the client gives up on this one.
			return "", &flyerbase.Error{Status: http.StatusUnauthorized, Message: err.Error()}
		}
		if err != nil {
			return "", err
		}
		return c.AccessToken, nil
	}, calls), nil
}
