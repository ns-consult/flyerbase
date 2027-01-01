package desk

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// A problem's hand-ins can collect on a branch of its repository until a
// person releases them to the main one (#669, #671). The checker reads from
// the repository what that branch holds and writes it down in
// branches/{problem}. Changes says what the next release would bring, and
// what a person needs to decide about it.

// branchOf is the branch that a problem's hand-ins collect on, or "" when it
// names none, or something that isn't a branch's name.
func branchOf(problem map[string]any) string {
	if b := str(problem, "branch"); problems.CheckBranch(b) == nil {
		return b
	}
	return ""
}

// Branch is what a problem's branch holds, as the checker last read it. A nil
// one holds nothing.
type Branch struct {
	Problem string `json:"problem"`
	// Branch is its name, Commit its newest commit, and Into the commit of the
	// main branch that it is built on.
	Branch string `json:"branch"`
	Commit string `json:"commit"`
	Into   string `json:"into"`
	// Changes are the hand-ins that are on it and not on the main branch, in
	// the order they went on.
	Changes []BranchChange `json:"changes"`
	// Releases says that the job in the repository which keeps it takes what the
	// problem's owner approves to the main branch.
	Releases bool `json:"releases,omitempty"`
	// At is when the checker read it.
	At time.Time `json:"at"`

	version uint64 // the document's, as it was read
}

// BranchChange is a hand-in on a problem's branch.
type BranchChange struct {
	Task   string `json:"task"`
	Handin string `json:"handin"`
	// Head is the commit of its pull request that passed the check, and Needs
	// the tasks whose changes it doesn't merge without.
	Head  string   `json:"head"`
	Needs []string `json:"needs,omitempty"`
	// Held says why the job in the repository can't take it to the main branch yet,
	// though the problem's owner approved it.
	Held string `json:"held,omitempty"`
}

// of is the hand-in of a task that is on the branch.
func (b *Branch) of(task string) (BranchChange, bool) {
	if b != nil {
		for _, c := range b.Changes {
			if c.Task == task {
				return c, true
			}
		}
	}
	return BranchChange{}, false
}

// Has says whether a hand-in is on the branch.
func (b *Branch) Has(handin string) bool {
	return b != nil && slices.ContainsFunc(b.Changes, func(c BranchChange) bool { return c.Handin == handin })
}

// onBranch reads what a problem's branch holds, with the desk's own
// credentials: nil for a problem without one, and until the checker has read
// it.
func (d *Desk) onBranch(ctx context.Context, p problem) (*Branch, error) {
	if p.branch == "" {
		return nil, nil
	}
	b, err := d.LastBranch(ctx, p.id)
	if err != nil || b == nil || b.Branch != p.branch { // the owner has named another one since
		return nil, err
	}
	return b, nil
}

// CollectsOn is the branch that a problem's hand-ins collect on until a release,
// or "" when each goes to the main one by itself, and for a problem that nobody has
// opened yet. The checker asks it, with its own credentials, as it does the rest of
// what follows.
func (d *Desk) CollectsOn(ctx context.Context, problemID string) (string, error) {
	doc, err := d.Data.Get(ctx, "problems/"+problemID)
	if status(err) == http.StatusNotFound {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return branchOf(doc.Data), nil
}

// LastBranch is what the checker wrote down last of the branch that a problem's
// work collects on, whichever that was then, and nil if it never has.
func (d *Desk) LastBranch(ctx context.Context, problemID string) (*Branch, error) {
	doc, err := d.Data.Get(ctx, "branches/"+problemID)
	if status(err) == http.StatusNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	b := Branch{version: doc.Version}
	raw, err := json.Marshal(doc.Data)
	if err == nil {
		err = json.Unmarshal(raw, &b)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", doc.Path, err)
	}
	return &b, nil
}

// WriteBranch writes down what a problem's branch holds now, in place of was,
// which LastBranch returned. Of two writes at once, the later one fails.
func (d *Desk) WriteBranch(ctx context.Context, was *Branch, now Branch) error {
	w := dataapi.BatchWrite{Op: "create", Path: "branches/" + now.Problem, Data: map[string]any{"branch": now.Branch,
		"commit": now.Commit, "into": now.Into, "changes": now.Changes, "releases": now.Releases, "at": stamp(now.At)}}
	if was == nil {
		w.Data["problem"] = now.Problem
	} else {
		w.Op, w.UpdateMask, w.IfVersion = "update", slices.Sorted(maps.Keys(w.Data)), &was.version
	}
	_, err := d.Data.Commit(ctx, w)
	return err
}

// ForgetBranch takes back what LastBranch returned, once the repository doesn't
// have the branch any more.
func (d *Desk) ForgetBranch(ctx context.Context, was *Branch) error {
	_, err := d.Data.Commit(ctx, dataapi.BatchWrite{Op: "delete", Path: "branches/" + was.Problem, IfVersion: &was.version})
	return err
}

// Changes are what passed on a problem and isn't on its repository's main
// branch yet.
type Changes struct {
	Problem    string `json:"problem"`
	Title      string `json:"title"`
	Repository string `json:"repository,omitempty"`
	// GetsRead says that the desk gives each change to an agent to read, since
	// the problem's rules lock its tests, and no person has weighed what those
	// miss. Then nobody has read one yet that has no readings.
	GetsRead bool `json:"getsRead,omitempty"`
	// Branch is the branch that they collect on, and Commit its newest commit
	// that the checker has read, at ReadAt. Without one, each waits for a
	// person to merge its pull request.
	Branch string    `json:"branch,omitempty"`
	Commit string    `json:"commit,omitempty"`
	ReadAt time.Time `json:"readAt,omitzero"`
	// Changes are in the order in which they passed, one for each task.
	Changes []Change `json:"changes"`
	// Waiting are changes that passed and stay off the branch until the problem's
	// owner has looked at them: members' ones where the problem has holdMembers, and
	// any that an agent has shown to let something through. Changes
	// doesn't have them. CanAdmit says that whoever asks is that owner, signed in as
	// themselves.
	Waiting  []Change `json:"waiting,omitempty"`
	CanAdmit bool     `json:"canAdmit,omitempty"`
	// Checking is how many tasks have a hand-in that waits for its verdict. One that
	// passes comes on the list.
	Checking int `json:"checking,omitempty"`
	// Releases says that a job in the repository takes what the problem's owner
	// approves here to the main branch, and CanApprove that whoever asks is that
	// owner, signed in as themselves.
	Releases   bool `json:"releases,omitempty"`
	CanApprove bool `json:"canApprove,omitempty"`
	// CanAnswer says that whoever asks can say whether a change on the branch is what
	// they meant: the problem's owner, signed in as themselves.
	CanAnswer bool `json:"canAnswer,omitempty"`
	// Request is where a person opens the pull request that releases those on the
	// branch, or finds it if it is open.
	Request string `json:"request,omitempty"`
	// Last is the newest release, if the checker has found one.
	Last *LastRelease `json:"last,omitempty"`
	// At is when the desk read it.
	At time.Time `json:"at"`
}

// LastRelease is what came to the main branch last, and when.
type LastRelease struct {
	Commit string    `json:"commit"`
	At     time.Time `json:"at"`
	Tasks  []string  `json:"tasks"`
	// Changes are what it brought, in the order in which that passed. Only who asks for
	// them gets them.
	Changes []Change `json:"changes,omitempty"`
}

// Change is a hand-in that passed, with what a person needs to decide about
// it.
type Change struct {
	Task  string `json:"task"`
	Title string `json:"title"`
	Area  string `json:"area,omitempty"`
	// Says is what people notice of the change, in one sentence for whoever
	// approves it, and Demo shows it to them. Not every spec has them.
	Says string `json:"says,omitempty"`
	Demo *Demo  `json:"demo,omitempty"`
	// Wants is what the task is for, in the words of whoever asked for it, if
	// it was asked for before it had tests.
	Wants string `json:"wants,omitempty"`
	// Whole are the items that the task is a part of, the one that somebody asked for
	// first.
	Whole []Whole `json:"whole,omitempty"`
	// Objective and DoneWhen are what the task asks for, as its locked spec
	// says it.
	Objective string   `json:"objective,omitempty"`
	DoneWhen  []string `json:"doneWhen,omitempty"`
	// Handin is the hand-in's id and Pull its pull request. The checker passed
	// the commits up to Head on top of Base.
	Handin   string    `json:"handin"`
	Pull     string    `json:"pull"`
	Head     string    `json:"head,omitempty"`
	Base     string    `json:"base,omitempty"`
	PassedAt time.Time `json:"passedAt,omitzero"`
	By       Maker     `json:"by"`
	// Hold is whose work it is, or what it lets through, while it waits for the owner's
	// yes to go on the problem's branch, and Admitted that yes.
	Hold     *Hold     `json:"hold,omitempty"`
	Admitted *Approved `json:"admitted,omitempty"`
	// OnBranch says that it is on the problem's branch, so that the next
	// release can bring it, and Needs names the tasks whose changes it doesn't
	// merge without. It can need another one all the same: only tests of the
	// changes that a release takes can tell.
	OnBranch bool     `json:"onBranch"`
	Needs    []string `json:"needs,omitempty"`
	// Tests are the locked tests that it passed, and Gap the wrong fixes that
	// they were known to let through when they were locked, if any.
	Tests []problems.PackageTests `json:"tests,omitempty"`
	Gap   *Gap                    `json:"gap,omitempty"`
	// Drops are the repository's own tests that go away with it.
	Drops []Dropped `json:"drops,omitempty"`
	// Touches are the areas where a mistake does the most harm that it changes
	// something in, such as sign-in or deployment, by the paths of its files.
	// Whoever approves it looks there for themselves: it stops nothing.
	Touches []problems.Touch `json:"touches,omitempty"`
	// Coverage is how much of its new code the tests run, and ReadFirst the
	// places in it where a review starts.
	Coverage  *problems.Coverage `json:"coverage,omitempty"`
	ReadFirst []Place            `json:"readFirst,omitempty"`
	// Checks are what whoever keeps the code looked at before it took a change without
	// locked tests, by name. The change passed all of them.
	Checks []string `json:"checks,omitempty"`
	// Readings are what agents found that read it, objections first, each
	// with a model of another family than its maker's. Where people lock the
	// tests, nobody is asked to read it.
	Readings []Reading `json:"readings,omitempty"`
	// View names what there is to see of it now, for an approval of just that.
	View string `json:"view"`
	// Approved is the yes of the problem's owner to a release with it, and Waits
	// the tasks whose changes it doesn't merge without and that don't go out: they
	// aren't approved, or wait for one that isn't. Held says why an approved one
	// doesn't go out though it waits for none of these, such as that the
	// repository's checks fail on what is approved without the rest.
	Approved *Approved `json:"approved,omitempty"`
	Waits    []string  `json:"waits,omitempty"`
	Held     string    `json:"held,omitempty"`
	// TakenBack is how the main branch took a release back that had brought it along
	// with others. It takes a new approval to get there again.
	TakenBack *TakenBack `json:"takenBack,omitempty"`
	// Answer is what the problem's owner said about its demo, last. It approves nothing.
	Answer *DemoAnswer `json:"answer,omitempty"`
}

// Dropped are tests that go away with a change, the file that they are in, and why, in the
// words of whoever wrote the task's tests.
type Dropped struct {
	Path  string   `json:"path"`
	Tests []string `json:"tests"`
	Why   string   `json:"why"`
}

// Demo is what a locked test that shows a change printed without it and with it.
type Demo struct {
	// Watch says in a sentence what to look at.
	Watch string `json:"watch"`
	// Before is from the check of the spec, on the commit that it was written
	// against, and After from the check of the hand-in. Where the test doesn't
	// even build without the change, Before's result is build-failed.
	Before *problems.Shown `json:"before,omitempty"`
	After  *problems.Shown `json:"after,omitempty"`
	// Story tells the two to somebody who doesn't know the item. It is there only if they
	// have the lines that it shows.
	Story *problems.Story `json:"story,omitempty"`
}

// Maker is who made a hand-in, as an attempt names its holder.
type Maker struct {
	Holder string `json:"holder"`
	Agent  string `json:"agent,omitempty"`
	Model  string `json:"model,omitempty"`
	Seat   string `json:"seat"`
}

// Changes lists what passed on a problem and isn't on the main branch yet,
// for c, whose credentials as carries. Whoever may read the problem may read
// it, as with its status: it names only hand-ins that passed.
func (d *Desk) Changes(ctx context.Context, as Client, c Caller, problemID string) (Changes, error) {
	return d.changes(ctx, as, c, problemID, false)
}

// changes is Changes, and with released also says of each change that the newest
// release brought what it says of those that wait.
func (d *Desk) changes(ctx context.Context, as Client, c Caller, problemID string, released bool) (Changes, error) {
	pd, err := as.Get(ctx, "problems/"+problemID)
	if err != nil {
		return Changes{}, err
	}
	p, now := problemOf(problemID, pd.Data), d.now()
	b, tasks, _, err := d.standingFor(ctx, c, p, now)
	if err != nil {
		return Changes{}, err
	}
	out := Changes{Problem: problemID, Title: str(pd.Data, "title"), Repository: repositoryOf(pd.Data), Branch: p.branch, GetsRead: p.reviewed(),
		Changes: []Change{}, Last: lastRelease(tasks), At: now}
	if b.branch != nil {
		out.Commit, out.ReadAt, out.Releases = b.branch.Commit, b.branch.At, b.branch.Releases
	}
	owns := c.Agent == "" && p.owns(c.Person)
	out.CanApprove, out.CanAdmit, out.CanAnswer = out.Releases && owns, p.branch != "" && owns, p.branch != "" && owns
	for _, ts := range p.unreleased(tasks) {
		if ts.Hold != nil {
			out.Waiting = append(out.Waiting, b.change(ts))
		} else {
			out.Changes = append(out.Changes, b.change(ts))
		}
	}
	if released && out.Last != nil {
		there := slices.DeleteFunc(slices.Clone(tasks), func(ts TaskStatus) bool {
			return ts.passing == nil || !slices.Contains(out.Last.Tasks, ts.Task)
		})
		inOrder(there)
		for _, ts := range there {
			out.Last.Changes = append(out.Last.Changes, b.change(ts))
		}
	}
	for _, ts := range tasks {
		if ts.State == StateChecking {
			out.Checking++
		}
	}
	for task, on := range waits(out.Changes) {
		i := slices.IndexFunc(out.Changes, func(c Change) bool { return c.Task == task })
		out.Changes[i].Waits = on
	}
	if slices.ContainsFunc(out.Changes, func(c Change) bool { return c.OnBranch }) {
		out.Request = problems.ReleaseLink(out.Repository, "", p.branch)
	}
	return out, nil
}

// unreleased are the tasks whose work passed and isn't on the main branch yet,
// in the order in which it passed. Where the problem has no branch of its own,
// a merged task's is there.
func (p problem) unreleased(tasks []TaskStatus) []TaskStatus {
	var out []TaskStatus
	for _, ts := range tasks {
		if ts.passing != nil && (ts.State == StateVerified || ts.State == StateMerged && p.branch != "" && ts.Released == nil) {
			out = append(out, ts)
		}
	}
	inOrder(out)
	return out
}

// inOrder sorts tasks whose work passed by when it did.
func inOrder(tasks []TaskStatus) {
	slices.SortStableFunc(tasks, func(x, y TaskStatus) int {
		return cmp.Or(x.verdict.at.Compare(y.verdict.at), strings.Compare(x.passing.Path, y.passing.Path))
	})
}

// passedCommits are the commits of a hand-in that its verdict is about: those up
// to head, on top of base.
func passedCommits(verdict string) (base, head string) {
	var v struct{ Base, Head string }
	_ = json.Unmarshal([]byte(verdict), &v) // one that says nothing names none
	return v.Base, v.Head
}

// change is what a person needs to decide about a task's hand-in that passed.
func (b *board) change(ts TaskStatus) Change {
	id, pull := lastSegment(ts.passing.Path), str(ts.passing.Data, "patch")
	c := Change{Task: ts.Task, Title: ts.Title, Wants: ts.Wants, Whole: b.whole(ts.Task), Area: ts.Area, Handin: id, Pull: pull, PassedAt: ts.verdict.at, Gap: ts.Gap, Readings: b.readings[id],
		Approved: b.approved[id], TakenBack: b.takenBack[id], Answer: b.answers[id], Hold: ts.Hold, Admitted: ts.Admitted}
	var body problems.Verdict
	if json.Unmarshal([]byte(ts.verdict.body), &body) == nil {
		c.Base, c.Head, c.Touches = body.Base, body.Head, body.Touches()
		if b.specs[ts.Spec].Path == "" {
			for _, g := range body.Gates {
				c.Checks = append(c.Checks, g.Name)
			}
		}
	}
	if l, err := problems.Parse(SpecFile, []byte(str(b.specs[ts.Spec].Data, "body"))); err == nil {
		c.Says, c.Objective, c.Tests = l.Spec.Says, l.Spec.Brief.Objective, l.Spec.Tests.MustPass
		for _, w := range l.Spec.Brief.DoneWhen {
			c.DoneWhen = append(c.DoneWhen, w.Text)
		}
		for _, f := range l.Spec.Tests.Files {
			if f.Drops != nil {
				c.Drops = append(c.Drops, Dropped{Path: f.Path, Tests: f.Drops.Tests, Why: f.Drops.Why})
			}
		}
		if d := l.Spec.Demo; d != nil {
			c.Demo = &Demo{Watch: d.Watch, After: body.Demo}
			for _, card := range b.cards[ts.Spec] { // the newest one first
				if c.Demo.Before = card.body.Demo; c.Demo.Before != nil {
					break
				}
			}
			if l.Story.HoldsFor(c.Demo.Before, c.Demo.After) {
				c.Demo.Story = l.Story
			}
		}
	}
	for _, a := range ts.Attempts {
		if a.Handin == id {
			c.By = Maker{Holder: a.Holder, Agent: a.Agent, Model: a.Model, Seat: a.Seat}
		}
	}
	c.ReadFirst, c.Coverage = ts.verdict.toReview(pull)
	if on, ok := b.branch.of(ts.Task); ok && on.Handin == id {
		c.OnBranch, c.Needs = true, on.Needs
	}
	c.View, c.Held = c.view(), b.held(ts.Task, id)
	return c
}

// held is why no release takes a hand-in yet that the problem's owner approved. What
// the job in the repository said of an approval that they took back doesn't count.
func (b *board) held(task, handin string) string {
	if on, ok := b.branch.of(task); ok && on.Handin == handin && b.approved[handin] != nil {
		return on.Held
	}
	return ""
}

// lastRelease is the newest release that brought any of the tasks' work. The
// checker gives all that came in together the same time.
func lastRelease(tasks []TaskStatus) *LastRelease {
	var last *LastRelease
	for _, ts := range tasks {
		r := ts.Released
		switch {
		case r == nil, len(ts.Parts) > 0: // whose work is that of its parts
		case last == nil || r.At.After(last.At):
			last = &LastRelease{Commit: r.Commit, At: r.At, Tasks: []string{ts.Task}}
		case r.At.Equal(last.At):
			last.Tasks = append(last.Tasks, ts.Task)
		}
	}
	return last
}

// branchAttention is what the branch that a problem's work collects on needs
// at now: a release of what is on it, or the owner's approval of one, and a look at
// whatever keeps it up to date, if it is late.
func (b *board) branchAttention(p problem, tasks []TaskStatus, now time.Time) []Attention {
	if p.branch == "" {
		return nil
	}
	releases := b.branch != nil && b.branch.Releases
	var on, late []string
	var there []Change
	for _, ts := range tasks {
		if ts.State == StateClosed || ts.Released != nil {
			continue
		}
		c, is := b.branch.of(ts.Task)
		since := ts.at
		if yes := ts.Admitted; yes != nil && yes.At.After(since) {
			since = yes.At
		}
		wait := now.Sub(since)
		switch counts := ts.passing != nil; {
		case counts && is && c.Handin == lastSegment(ts.passing.Path):
			there = append(there, Change{Task: ts.Task, Needs: c.Needs, Approved: ts.Approved, Held: ts.Held})
			if !releases || ts.Approved == nil {
				on = append(on, ts.Task)
			}
		case ts.at.IsZero() || wait <= BranchWithin || ts.Hold != nil:
		case ts.State == StateVerified:
			late = append(late, fmt.Sprintf("%s passed %s ago and isn't on it", ts.Task, words(wait.Truncate(time.Hour))))
		case is && !counts:
			late = append(late, fmt.Sprintf("the change on it for %s stopped counting more than %s ago", ts.Task, words(wait.Truncate(time.Hour))))
		}
	}
	var held []Attention
	if releases {
		stay := waits(there)
		for _, c := range there {
			switch {
			case c.Approved == nil || len(stay[c.Task]) > 0:
			case c.Held != "":
				held = append(held, Attention{Reason: NeedsRelease, Detail: fmt.Sprintf("%s is approved, but doesn't go to the main branch yet. %s", c.Task, c.Held),
					Fix: fmt.Sprintf("If it needs another change, approve that too. Or take your approval of it back: flyerbase desk approve -problem %s -take-back %s", p.id, c.Task)})
			case now.Sub(c.Approved.At) > BranchWithin:
				late = append(late, fmt.Sprintf("%s was approved %s ago and isn't on the main branch", c.Task, words(now.Sub(c.Approved.At).Truncate(time.Hour))))
			}
		}
	}
	var out []Attention
	if n := len(on); n > 0 {
		a := Attention{Reason: NeedsRelease, Detail: fmt.Sprintf("%s passed every check and %s on %s: %s.", changesWord(n), plural(n, "is", "are"), p.branch, strings.Join(on, ", "))}
		switch {
		case p.untested:
			a.Detail = fmt.Sprintf("%s %s on %s, and %s no release yet: %s.", changesWord(n), plural(n, "is", "are"), p.branch, plural(n, "is in", "are in"), strings.Join(on, ", "))
			a.Fix = "Try what is new there, then release it on the Release page."
		case releases:
			a.Detail += fmt.Sprintf(" %s to the main branch once the problem's owner approves %s.", plural(n, "It goes", "They go"), plural(n, "it", "them"))
			a.Fix = fmt.Sprintf("Approve what should be on the main branch. This shows what each change does, and asks: flyerbase desk approve -problem %s -all", p.id)
		default:
			a.Detail += fmt.Sprintf(" No release has taken %s to the main branch yet.", plural(n, "it", "them"))
			a.Fix = fmt.Sprintf("Release what should be on the main branch. This says what each change does: flyerbase desk changes -problem %s", p.id)
		}
		out = append(out, a)
	}
	out = append(out, held...)
	if len(late) > 0 {
		out = append(out, Attention{Reason: NeedsBranch,
			Detail: fmt.Sprintf("The branch %s doesn't keep up: %s.", p.branch, strings.Join(late, ", and ")),
			Fix:    "Look at the last runs of the job that keeps it up to date in the repository: it may have stopped."})
	}
	return out
}

// changesWord counts changes.
func changesWord(n int) string { return fmt.Sprintf("%d %s", n, plural(n, "change", "changes")) }

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
