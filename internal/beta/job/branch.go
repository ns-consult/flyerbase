package job

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/beta"
)

// The commits of a problem's branch. The newest one says what is on it:
//
//	main:  X1 ------- X2
//	         \          \
//	branch:   K1-A-B-E1--K2-B-C-E2-D-E3
//
// K starts the branch anew on a commit of the main one, whose files it has: its
// first parent is that commit and its second one what the branch had, so that the
// branch never loses a commit and nobody has to force it. Then comes one commit
// for each change. E changes no file. It says what is there, and what was left out
// and why. What passes later goes on top, and ends in an E again.
//
// The changes aren't merges of their pull requests. Those would stay in the
// branch's history after a change has come off it: when its author puts it right,
// git would take what is in the history for something the branch has already.

// tip is what the branch has.
type tip struct {
	commit string    // its newest commit, or "" while there is no such branch
	at     time.Time // of the commit that says what is on it
	state  *beta.State
	// strange says that someone else pushed to the branch after that commit, so
	// that what the state says isn't what is there.
	strange bool
}

// tip reads what the branch has at a commit.
func (b builder) tip(ctx context.Context, problem, commit string) (tip, error) {
	t := tip{commit: commit}
	if commit == "" {
		return t, nil
	}
	// Nobody else pushes there, but someone may have.
	const most = "--max-count=200"
	out, err := b.run(ctx, nil, "log", "-z", "--first-parent", most, "--format=%H%n%ct%n%B", commit)
	if err != nil {
		return tip{}, err
	}
	for _, c := range split(out) {
		id, rest, _ := strings.Cut(c, "\n")
		date, message, _ := strings.Cut(rest, "\n")
		s, err := beta.Parse(message)
		if err != nil {
			if !errors.Is(err, beta.ErrNoState) {
				return tip{}, fmt.Errorf("%s of %s: %w", short(id), b.branch, err)
			}
			t.strange = true
			continue
		}
		if s.Problem != problem {
			return tip{}, fmt.Errorf("the branch %s is for problem %s, and each problem needs one of its own", b.branch, s.Problem)
		}
		n, err := strconv.ParseInt(date, 10, 64)
		if err != nil {
			return tip{}, err
		}
		t.at, t.state = time.Unix(n, 0).UTC(), &s
		return t, nil
	}
	return t, nil
}

// has says whether the branch has these changes, in this order and with nothing
// else, on this commit of the main one.
func (t tip) has(into string, on []entry) bool {
	return t.starts(into, on) && len(on) == len(t.state.Changes)
}

// starts says whether all that the branch has is what a line starts with.
func (t tip) starts(into string, on []entry) bool {
	if t.state == nil || t.strange || t.state.Into != into || len(t.state.Changes) > len(on) {
		return false
	}
	for i, c := range t.state.Changes {
		if c.Handin != on[i].handin || c.Head != on[i].Head {
			return false
		}
	}
	return true
}

// state is what the branch's newest commit says once it has a line.
func (b builder) state(problem string, l line) beta.State {
	s := beta.State{Problem: problem, Into: l.into, Changes: []beta.Change{}, Releases: b.releases}
	for i, e := range l.on {
		c := e.change()
		c.Needs, c.Held = l.needs[i], b.held[e.handin]
		s.Changes = append(s.Changes, c)
	}
	for _, o := range l.out {
		s.Out = append(s.Out, o.Out)
	}
	return s
}

// put makes the commits that give the branch a line, and returns the newest one.
// They go on top of what the branch has if the line starts with that, and start it
// anew if not. It is the same commit as before if there is nothing new to say.
func (b builder) put(ctx context.Context, problem string, t tip, l line, now time.Time) (string, error) {
	s := b.state(problem, l)
	if t.has(l.into, l.on) && sameOut(t.state.Out, s.Out) && t.state.Releases == s.Releases &&
		slices.EqualFunc(t.state.Changes, s.Changes, func(was, now beta.Change) bool { return was.Held == now.Held }) {
		return t.commit, nil
	}
	at, from := t.commit, 0
	if t.starts(l.into, l.on) {
		from = len(t.state.Changes)
	} else {
		parents := []string{l.into}
		if t.commit != "" {
			parents = append(parents, t.commit)
		}
		var err error
		if at, err = b.commit(ctx, l.into, fmt.Sprintf("%s, anew on %s of %s", b.branch, short(l.into), b.main), bot, now, parents...); err != nil {
			return "", err
		}
	}
	for i := from; i < len(l.on); i++ {
		var err error
		if at, err = b.commit(ctx, l.commits[i], l.on[i].message(), l.on[i].by, l.on[i].at, at); err != nil {
			return "", err
		}
	}
	message, err := b.says(l, s)
	if err != nil {
		return "", err
	}
	return b.commit(ctx, at, message, bot, now, at)
}

// sameOut says whether the branch says already what was left out. It may name more
// than that: those are back with their agents.
func sameOut(was, now []beta.Out) bool {
	return !slices.ContainsFunc(now, func(o beta.Out) bool {
		return !slices.ContainsFunc(was, func(w beta.Out) bool {
			return w.Handin == o.Handin && w.Why == o.Why && reflect.DeepEqual(w.Broke, o.Broke)
		})
	})
}

// says is the message of the branch's newest commit.
func (b builder) says(l line, s beta.State) (string, error) {
	last, err := s.Line()
	if err != nil {
		return "", err
	}
	var m strings.Builder
	fmt.Fprintf(&m, "What is on %s\n\n", b.branch)
	switch n := len(l.on); n {
	case 0:
		fmt.Fprintf(&m, "%s of %s, and nothing else yet.\n", short(l.into), b.main)
	default:
		fmt.Fprintf(&m, "%s of %s, and %s on top:\n\n", short(l.into), b.main, plural(n, "this change", "these changes"))
		for _, e := range l.on {
			fmt.Fprintf(&m, "- %s\n", e.titled())
		}
	}
	if len(l.out) > 0 {
		m.WriteString("\nLeft out:\n\n")
		for _, o := range l.out {
			fmt.Fprintf(&m, "- %s: %s\n", o.Task, strings.Join(strings.Fields(o.Why), " "))
		}
	}
	if held := slices.DeleteFunc(slices.Clone(s.Changes), func(c beta.Change) bool { return c.Held == "" }); len(held) > 0 {
		m.WriteString("\nApproved, but not released yet:\n\n")
		for _, c := range held {
			fmt.Fprintf(&m, "- %s: %s\n", c.Task, strings.Join(strings.Fields(c.Held), " "))
		}
	}
	m.WriteString("\nThis commit changes no file. Its last line is for the checker.\n\n" + last)
	return m.String(), nil
}

// short is a commit's id for people.
func short(id string) string { return id[:min(len(id), 12)] }
