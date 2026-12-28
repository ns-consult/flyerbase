package desk

import (
	"cmp"
	"encoding/json"
	"slices"
	"strings"

	"github.com/ns-consult/flyerbase/internal/problems"
)

// Where a person matters most (#1093). A board with many tasks doesn't say which of them
// a person's eyes are worth the most on, so the desk names a few: none of them has to be
// looked at, and nothing waits for that.

// maxMatters is how many tasks the desk names: more would be a list to work through.
const maxMatters = 3

// Why a person's eyes are worth the most on a task.
const (
	// MattersDisagree: its change passed every test, and an agent that read it objects.
	MattersDisagree = "disagree"
	// MattersTouches: its change touches something where a mistake does the most harm.
	MattersTouches = "touches"
	// MattersUnbroken: none of the wrong fixes that agents wrote got past its tests, and
	// a person can still say how they would break it.
	MattersUnbroken = "unbroken"
)

// Matter is a task that a person's eyes are worth the most on.
type Matter struct {
	Task string `json:"task"`
	Why  string `json:"why"`
	// Agent is the one that objects, and Says what it says.
	Agent string `json:"agent,omitempty"`
	Says  string `json:"says,omitempty"`
	// Touches says in words what the change touches.
	Touches []string `json:"touches,omitempty"`
	// Fakes is how many wrong fixes the tests caught.
	Fakes int `json:"fakes,omitempty"`
}

// matters picks the tasks where a person matters most: one of each kind if there is one,
// then more in that order.
func (b *board) matters(p problem, tasks []TaskStatus) []Matter {
	var kinds [3][]Matter
	waiting := p.unreleased(tasks)
	slices.Reverse(waiting) // the newest first
	for _, ts := range waiting {
		if ts.Approved != nil || b.takenBack[lastSegment(ts.passing.Path)] != nil {
			continue
		}
		if m, ok := b.disagree(ts); ok {
			kinds[0] = append(kinds[0], m)
			continue
		}
		var v problems.Verdict
		if json.Unmarshal([]byte(ts.verdict.body), &v) != nil {
			continue
		}
		m := Matter{Task: ts.Task, Why: MattersTouches}
		for _, t := range v.Touches() {
			m.Touches = append(m.Touches, cmp.Or(t.Words, t.Area))
		}
		if len(m.Touches) > 0 {
			kinds[1] = append(kinds[1], m)
		}
	}
	for _, ts := range tasks {
		if ts.TriesNext == "" || len(ts.Angles) > 0 {
			continue
		}
		if tried, past := b.fakesOn(ts.Task); tried >= MinFakes && past == 0 {
			kinds[2] = append(kinds[2], Matter{Task: ts.Task, Why: MattersUnbroken, Fakes: tried})
		}
	}
	// Whoever attacks its tests next does more with a person's idea than whoever reads its
	// change, and tests that caught more are the harder ones to break.
	next := map[string]string{}
	for _, ts := range tasks {
		next[ts.Task] = ts.TriesNext
	}
	slices.SortStableFunc(kinds[2], func(x, y Matter) int {
		return cmp.Or(strings.Compare(next[x.Task], next[y.Task]), cmp.Compare(y.Fakes, x.Fakes))
	})
	var out []Matter
	named := func(m Matter) bool {
		return slices.ContainsFunc(out, func(o Matter) bool { return o.Task == m.Task })
	}
	for _, k := range kinds {
		if i := slices.IndexFunc(k, func(m Matter) bool { return !named(m) }); i >= 0 {
			out = append(out, k[i])
		}
	}
	for _, m := range slices.Concat(kinds[0], kinds[1], kinds[2]) {
		if len(out) < maxMatters && !named(m) {
			out = append(out, m)
		}
	}
	order := []string{MattersDisagree, MattersTouches, MattersUnbroken}
	slices.SortStableFunc(out, func(x, y Matter) int {
		return cmp.Compare(slices.Index(order, x.Why), slices.Index(order, y.Why))
	})
	return out
}

// disagree finds the newest objection to a change that passed. One whose own test shows
// nothing doesn't count.
func (b *board) disagree(ts TaskStatus) (Matter, bool) {
	var last *Reading
	for _, r := range b.readings[lastSegment(ts.passing.Path)] {
		if r.Objects && (r.Test == nil || r.Test.Result != TestsShowNothing) && (last == nil || r.At.After(last.At)) {
			last = &r
		}
	}
	if last == nil {
		return Matter{}, false
	}
	return Matter{Task: ts.Task, Why: MattersDisagree, Agent: last.Agent, Says: last.Says}, true
}

// fakesOn counts the wrong fixes that were tried on any version of a task's tests, and
// those that got past one, by the checker's cards.
func (b *board) fakesOn(task string) (tried, past int) {
	seen := map[string]bool{}
	for _, spec := range b.versionsOf(task) {
		cs := b.cards[lastSegment(spec.Path)]
		if len(cs) == 0 {
			continue
		}
		for _, f := range cs[0].body.Fakes {
			if f.Untested {
				continue
			}
			seen[f.Patch] = seen[f.Patch] || gotPast(f)
		}
	}
	for _, got := range seen {
		if got {
			past++
		}
	}
	return len(seen), past
}
