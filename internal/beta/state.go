// Package beta is about the branch that a problem's verified work collects on
// until a person releases it (issue #669, ADR-0023): the main branch, plus every
// change that passed its check and fits in with the others. A job in the
// repository keeps it, and its newest commit says what is on it, and what was
// left out and why. The checker goes by that. So the job can't write to the desk,
// and the checker can't write to the repository.
package beta

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// State is what the newest commit of such a branch says of it.
type State struct {
	// Problem is the problem whose work it has: a branch is for one.
	Problem string `json:"problem"`
	// Into is the commit of the main branch that it is built on.
	Into string `json:"into"`
	// Changes are on it, in the order they went on.
	Changes []Change `json:"changes"`
	// Out are the ones that it can't have with the others on it.
	Out []Out `json:"out,omitempty"`
	// Releases says that the job which keeps it takes the changes that the
	// problem's owner approves to the main branch.
	Releases bool `json:"releases,omitempty"`
}

// Change is a hand-in that passed its check.
type Change struct {
	Task   string `json:"task"`
	Handin string `json:"handin"`
	// Head is the commit of its pull request that passed.
	Head string `json:"head"`
	// Needs are the tasks whose changes it doesn't merge without.
	Needs []string `json:"needs,omitempty"`
	// Held says why no release takes it yet, though the problem's owner approved it.
	Held string `json:"held,omitempty"`
}

// Out is a change that was left out of the branch.
type Out struct {
	Change
	// Broke are the checks and tests of the branch that fail with it. Without
	// any, it conflicts with what is there.
	Broke []string `json:"broke,omitempty"`
	// Why says it for whoever takes the task next.
	Why string `json:"why"`
}

// ErrNoState means that a commit doesn't say what is on its branch: the job that
// keeps the branch didn't make it.
var ErrNoState = errors.New("it doesn't say what is on the branch")

const stateKey = "Flyerbase-Beta: "

// Line is the last line of the branch's newest commit.
func (s State) Line() (string, error) {
	if err := s.check(); err != nil {
		return "", err
	}
	if s.Changes == nil {
		s.Changes = []Change{}
	}
	b, err := json.Marshal(s)
	return stateKey + string(b), err
}

// Parse reads what a commit with this message says of its branch. Only its last
// line counts, which the job writes: titles and reasons come before it.
func Parse(message string) (State, error) {
	message = strings.TrimSpace(message)
	line, ok := strings.CutPrefix(message[strings.LastIndexByte(message, '\n')+1:], stateKey)
	if !ok {
		return State{}, ErrNoState
	}
	var s State
	err := json.Unmarshal([]byte(line), &s)
	if err == nil {
		err = s.check()
	}
	if err != nil {
		return State{}, fmt.Errorf("what it says is on the branch: %w", err)
	}
	return s, nil
}

var (
	commitRE = regexp.MustCompile(`^[0-9a-f]{40,64}$`)
	nameRE   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
)

func (s State) check() error {
	switch {
	case !nameRE.MatchString(s.Problem):
		return fmt.Errorf("%q isn't a problem's name", s.Problem)
	case !commitRE.MatchString(s.Into):
		return fmt.Errorf("it is built on %q, which isn't a commit", s.Into)
	}
	seen, tasks := map[string]bool{}, map[string]bool{}
	for _, c := range s.Changes {
		if err := c.check(seen); err != nil {
			return err
		}
		if tasks[c.Task] {
			return fmt.Errorf("it has two changes for task %s", c.Task)
		}
		tasks[c.Task] = true
	}
	for _, o := range s.Out {
		if err := o.check(seen); err != nil {
			return err
		}
		if strings.TrimSpace(o.Why) == "" {
			return fmt.Errorf("it doesn't say why hand-in %s was left out", o.Handin)
		}
	}
	return nil
}

// Check says whether the change names a task, a hand-in and a commit.
func (c Change) Check() error { return c.check(map[string]bool{}) }

func (c Change) check(seen map[string]bool) error {
	switch {
	case !nameRE.MatchString(c.Task) || !nameRE.MatchString(c.Handin):
		return fmt.Errorf("%q isn't a hand-in to a task, or %q isn't a task", c.Handin, c.Task)
	case !commitRE.MatchString(c.Head):
		return fmt.Errorf("hand-in %s is at %q, which isn't a commit", c.Handin, c.Head)
	case seen[c.Handin]:
		return fmt.Errorf("it names hand-in %s twice", c.Handin)
	}
	seen[c.Handin] = true
	return nil
}

// A release takes changes from the branch to the main one. Each commit that does
// has a line for every hand-in in it. The lines are still there when a person
// merges the release as one commit. They are a hint and no more: whoever may have
// a pull request merged can write one.
const changeKey = "Flyerbase-Change:"

// changeRE lets a name go to the next line, since what makes one commit of
// several can wrap long lines.
var changeRE = regexp.MustCompile(`(?m)^[ \t]*` + changeKey + `\s+(\S+)[ \t\r]*$`)

// ChangeLine is the line that says that a commit has a hand-in's change.
func ChangeLine(handin string) string { return changeKey + " " + handin }

// Taken are the hand-ins whose changes a commit with this message says it has,
// in the order they went on.
func Taken(message string) []string {
	var ids []string
	for _, m := range changeRE.FindAllStringSubmatch(message, -1) {
		ids = append(ids, m[1])
	}
	return ids
}
