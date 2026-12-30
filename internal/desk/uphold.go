package desk

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/dataapi"
)

// Saying that a task's tests are right after all. An attempt that gives a task back as
// spec_seems_wrong takes it off the desk for everybody, until new tests are locked. If
// that was a mistake, such as while the branch was missing something for a while, no new
// tests are needed. Whoever said it can take it back, and an owner of the problem can
// overrule it. No other agent can, not even one of the owner's: whether the tests are
// right is what the two of them disagree about.

// Upheld says that a task's tests are right, although an attempt gave it back saying
// that they seem wrong.
type Upheld struct {
	// By is the owner of the problem who said so. TakenBack says that it was whoever
	// had called the tests wrong. One of them is set.
	By        string    `json:"by,omitempty"`
	TakenBack bool      `json:"takenBack,omitempty"`
	Reason    string    `json:"reason"`
	At        time.Time `json:"at"`
}

// callsWrong says that an attempt gave its task back since its tests seem wrong, and that
// this still stands.
func (r Release) callsWrong() bool { return r.Why == WhySpecSeemsWrong && r.Upheld == nil }

// uphold fills in which of a problem's releases don't stand any more that called tests
// wrong. It asks for nothing where none did.
func (d *Desk) uphold(ctx context.Context, problemID string, rs []Release) error {
	if !slices.ContainsFunc(rs, func(r Release) bool { return r.Why == WhySpecSeemsWrong }) {
		return nil
	}
	docs, err := d.byProblem(ctx, "upheld", problemID)
	if status(err) == http.StatusForbidden { // a desk that is rolled out before the rules that know them
		slog.WarnContext(ctx, "the problems' rules don't know upheld tests yet", "problem", problemID, "err", err)
		return nil
	}
	if err != nil {
		return err
	}
	by := map[string]*Upheld{}
	for _, doc := range docs {
		back, _ := doc.Data["takenBack"].(bool)
		by[lastSegment(doc.Path)] = &Upheld{By: str(doc.Data, "by"), TakenBack: back, Reason: str(doc.Data, "reason"), At: bornAt(doc)}
	}
	for i := range rs {
		if rs[i].Why == WhySpecSeemsWrong {
			rs[i].Upheld = by[rs[i].id]
		}
	}
	return nil
}

// mover is who put a task back whose tests this attempt had called wrong.
func (r Release) mover() *Mover {
	if r.Upheld.TakenBack {
		return mover(r.Holder, r.Agent)
	}
	return mover(r.Upheld.By, "")
}

// TestsUpheld is a task whose locked tests hold after all.
type TestsUpheld struct {
	Problem string `json:"problem"`
	Task    string `json:"task"`
	// SpecHash is the version of the tests that holds.
	SpecHash string `json:"specHash"`
	Upheld
}

// Uphold says that a task's locked tests are right, as c, whose credentials as carries,
// and gives the task out again with them. c called them wrong, or is an owner of the
// problem by themselves.
func (d *Desk) Uphold(ctx context.Context, as Client, c Caller, task, reason string) (TestsUpheld, error) {
	reason, err := whyNot(reason, "say why its tests are right after all")
	if err != nil {
		return TestsUpheld{}, err
	}
	t, err := as.Get(ctx, "tasks/"+task)
	if err != nil {
		return TestsUpheld{}, fmt.Errorf("task %s: %w", task, err)
	}
	p, err := d.problem(ctx, str(t.Data, "problem"))
	if err != nil {
		return TestsUpheld{}, err
	}
	if s := str(t.Data, "status"); s != "open" {
		return TestsUpheld{}, fmt.Errorf("task %s is %s, so nothing keeps it from anybody", task, s)
	}
	b, err := d.board(ctx, p)
	if err != nil {
		return TestsUpheld{}, err
	}
	lock, locked := newestLocks(b.locks)[task]
	if !locked {
		return TestsUpheld{}, fmt.Errorf("task %s has no locked tests, so nobody can have called them wrong", task)
	}
	releases, err := d.releases(ctx, p.id)
	if err != nil {
		return TestsUpheld{}, err
	}
	hash := str(lock.Data, "specHash")
	wrong := slices.DeleteFunc(releases, func(r Release) bool {
		return r.Task != task || r.SpecHash != hash || r.For == ForTests || !r.callsWrong()
	})
	if len(wrong) == 0 {
		return TestsUpheld{}, fmt.Errorf("nobody says that the locked tests of task %s are wrong, or that has been taken back", task)
	}
	if newest, ok := b.newest[task]; ok && str(newest.Data, "hash") != hash {
		return TestsUpheld{}, fmt.Errorf("task %s has a newer version of its tests, %s, and goes back to the agents once that is locked", task, lastSegment(newest.Path))
	}
	out := TestsUpheld{Problem: p.id, Task: task, SpecHash: hash, Upheld: Upheld{Reason: reason, At: d.now()}}
	owner := c.Agent == "" && p.owns(c.Person)
	if owner {
		out.By = c.Person
	} else {
		out.TakenBack = true
		for _, r := range wrong {
			if c.Agent != "" && r.Agent != c.Agent || r.Holder != c.holder() {
				return TestsUpheld{}, fmt.Errorf("%w: only whoever called the tests of task %s wrong takes that back, or an owner of the problem overrules it, signed in as themselves. %s", ErrNotAllowed, task, d.toUphold(p.id, task))
			}
		}
	}
	var writes []dataapi.BatchWrite
	for _, r := range wrong {
		data := map[string]any{"problem": p.id, "task": task, "release": r.id, "specHash": hash, "reason": reason, "createdAt": stamp(out.At)}
		if owner {
			data["by"] = c.Person
		} else {
			data["takenBack"] = true
		}
		writes = append(writes, dataapi.BatchWrite{Op: "create", Path: "upheld/" + r.id, Data: data})
	}
	res, err := as.Commit(ctx, writes...)
	path, _ := conflict(err)
	switch {
	case strings.HasPrefix(path, "upheld/"):
		return TestsUpheld{}, fmt.Errorf("the tests of task %s hold already", task)
	case status(err) == http.StatusForbidden:
		return TestsUpheld{}, fmt.Errorf("%w: only whoever called the tests of task %s wrong, or an owner of problem %s, says that they are right: %w", ErrNotAllowed, task, p.id, err)
	case err != nil:
		return TestsUpheld{}, err
	}
	d.moved(p.id)
	return out, d.shows(ctx, writes[0].Path, res)
}

// toUphold is what an owner does to say that a task's tests are right: an agent that
// can't tells its person.
func (d *Desk) toUphold(problemID, task string) string {
	at := fmt.Sprintf("flyerbase desk uphold -task %s -why REASON -token-file FILE", task)
	if d.PagesURL == "" {
		return "An owner does it with: " + at
	}
	return fmt.Sprintf("An owner does it on %s/problems/?problem=%s&task=%s, or with: %s", d.PagesURL, problemID, task, at)
}
