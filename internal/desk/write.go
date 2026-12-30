package desk

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// Writing tests (#674). An item that a person added needs tests before anyone
// can make its change. Tests that an attack got past, or that whoever made the
// change calls wrong, need another version. The desk hands those out as it does
// tasks, with the same lease: one agent at a time has a task, for one of the
// two. What the board says that a task needs decides, so that an agent gets what
// people see there, and so that a person hears of it when no agent can help or
// none comes.

// ForTests is what a lease is for whose holder writes the task's tests.
const ForTests = "tests"

// WhyUnclear is why a writer gives a task back that doesn't say what it asks
// for. They ask on the board what a person has to decide, and nobody gets the
// task until somebody has answered.
const WhyUnclear = "unclear"

// WriterWhys are the reasons Release takes from someone who writes a task's
// tests. There is none for tests that are right as they are: whoever finds
// those publishes a version that says what the others missed.
var WriterWhys = []string{WhyUnclear, WhyNeedsOtherTask, WhyTooBig, WhyOutOfTime, WhyOther}

const (
	// WriteWithin is how long a task waits for an agent to write its tests
	// before it needs a person who sends one.
	WriteWithin = 15 * time.Minute
	// WriterStays is how long an agent that wrote tests for a problem may come and
	// write more of them after it was last at the desk. It makes a change on its own
	// machine meanwhile, or gets one ready.
	WriterStays = time.Hour
	// maxReturns is how many locked versions of a task's tests a writer gets
	// back from those who tried them. After another, a person has a look: new
	// tests alone don't seem to help.
	maxReturns = 2
	// publishTime is how long the call that published a version has to end the
	// lease that it was written on. After that the desk ends it by itself.
	publishTime = time.Minute
)

var (
	// ErrNoItem means that no task needs tests from the caller.
	ErrNoItem = errors.New("no task needs tests")
	// ErrSameTests means that a writer published the version that needs another
	// one.
	ErrSameTests = errors.New("the same tests again")
)

// seat is who has or had a task: a person or a house agent, and with which
// agent.
type seat struct{ holder, agent string }

// WriteNext gives the caller a task whose tests they write, and a lease on it.
// A caller that already has one gets that one back. Otherwise the desk picks,
// from the tasks that need tests by the board, one whose tests need another
// version, or else the one that has waited longest. It skips a task whose tests
// the caller called wrong: somebody else decides what they should say. A caller
// that was told which task to do names it as only, and gets that one or hears
// what keeps it from them. The lease counts against the caller's limit, and its
// tokens against the problem's budget, as those for a task's change do.
// Publishing a version ends it.
func (d *Desk) WriteNext(ctx context.Context, c Caller, problemID, only string) (Lease, error) {
	p, err := d.member(ctx, c, problemID)
	if err != nil {
		return Lease{}, err
	}
	if err := p.writes(c); err != nil {
		return Lease{}, err
	}
	now := d.now()
	held, mine, err := d.leased(ctx, c, p.id, now)
	if err != nil {
		return Lease{}, err
	}
	if mine != nil && mine.For != ForTests {
		return Lease{}, mine.first()
	}
	b, tasks, err := d.standing(ctx, p, now)
	if err != nil {
		return Lease{}, err
	}
	asked := tasks
	if only != "" {
		i := slices.IndexFunc(tasks, func(ts TaskStatus) bool { return ts.Task == only })
		if i < 0 {
			return Lease{}, fmt.Errorf("problem %s has no task %s", p.id, only)
		}
		asked = tasks[i : i+1]
	}
	if mine != nil {
		if needTests(tasks, mine.Task) {
			if only != "" && only != mine.Task {
				return Lease{}, mine.first()
			}
			return *mine, nil
		}
		// The version that ends it is there, and ending it failed then.
		err := d.onHeld(ctx, c, mine.Task, func(l Lease) error { return d.takeBack(ctx, b, l, now) })
		if err != nil && !errors.Is(err, ErrNotHolder) {
			return Lease{}, err
		}
		if held, _, err = d.leased(ctx, c, p.id, now); err != nil {
			return Lease{}, err
		}
	}
	releases, err := d.releases(ctx, p.id)
	if err != nil {
		return Lease{}, err
	}
	if err := d.affords(ctx, p, held, releases, now); err != nil {
		return Lease{}, err
	}
	cands, kept := b.forWriter(c, asked)
	if len(cands) > 0 {
		if err := d.allows(ctx, c, now); err != nil {
			return Lease{}, err
		}
	}
	for i, cd := range cands {
		if i == maxClaims {
			break
		}
		if l, ok, err := d.take(ctx, p, c, cd, held, now); err != nil || ok {
			return l, err
		}
	}
	switch {
	case len(cands) > 0:
		return Lease{}, fmt.Errorf("%w on problem %s: others took the ones that did; ask again", ErrNoItem, p.id)
	case only == "":
		return Lease{}, fmt.Errorf("%w on problem %s: %s", ErrNoItem, p.id, kept)
	case len(kept) == 0:
		return Lease{}, fmt.Errorf("task %s of problem %s isn't open any more", only, p.id)
	}
	return Lease{}, fmt.Errorf("%w on problem %s: %s, the one you asked for, %s", ErrNoItem, p.id, only, strings.TrimPrefix(kept[0], "1 "))
}

// writes says why c, who works on the problem, may not write a task's tests, or
// nil if they may: those whom publishing would refuse, and an agent whose tests
// the problem's rules would never lock.
func (p problem) writes(c Caller) error {
	if err := p.drafts(c); err != nil {
		return err
	}
	if p.lockAfter > 0 && c.Agent != "" && problems.ModelFamily(c.Model) == "" {
		return fmt.Errorf("%w: problem %s's rules lock tests once a model of another family than their writer's has attacked them, and yours (%s) names no family that they know, so they would lock none of yours", ErrNotAllowed, p.id, c.Model)
	}
	return nil
}

// standing is a problem's board, and where its tasks stand at now.
func (d *Desk) standing(ctx context.Context, p problem, now time.Time) (*board, []TaskStatus, error) {
	b, tasks, _, err := d.standingFor(ctx, Caller{}, p, now)
	return b, tasks, err
}

// standingFor is standing as c may see it, with where the problem's agents are.
func (d *Desk) standingFor(ctx context.Context, c Caller, p problem, now time.Time) (*board, []TaskStatus, []AgentStatus, error) {
	for i := 1; ; i++ {
		b, err := d.board(ctx, p)
		if err != nil {
			return nil, nil, nil, err
		}
		tasks, agents, err := d.taskStatuses(ctx, c, p, b, now)
		if err == nil && b.beforeAYes() && i < tries {
			continue
		}
		return b, tasks, agents, err
	}
}

// needTests says that a task needs tests, or another version of them, which
// somebody may write already.
func needTests(tasks []TaskStatus, task string) bool {
	return slices.ContainsFunc(tasks, func(ts TaskStatus) bool { return ts.Task == task && len(ts.toWrite) > 0 })
}

// forWriter lists the tasks whose tests the caller may write, the first to take
// in front, and says what keeps the other open ones from them.
func (b *board) forWriter(c Caller, tasks []TaskStatus) ([]candidate, tally) {
	var cands []candidate
	var writing, yours, inParts, judged, later, person, waiting, ready int
	for _, ts := range tasks {
		switch {
		case ts.Status != "open", ts.State == StateMerged:
		case ts.State == StateInParts:
			inParts++
		case len(ts.toWrite) > 0 && ts.Writing != nil:
			writing++
		case len(ts.toWrite) > 0 && slices.Contains(ts.calledWrong, seat{c.holder(), c.Agent}):
			yours++
		case len(ts.toWrite) > 0:
			cands = append(cands, candidate{task: ts.Task, what: ForTests, created: ts.created})
		case ts.later:
			later++
		case ts.Split != nil && ts.waitsForYes(ts.Split.Question) && !ts.forPerson(NeedsSplit):
			judged++
		case ts.forPerson(NeedsSpec, NeedsSpecFix, NeedsOverAttempts, NeedsAnswer, NeedsSplit, NeedsOtherTask):
			person++
		case ts.State == StateNoLock:
			waiting++
		default:
			ready++
		}
	}
	slices.SortFunc(cands, func(x, y candidate) int {
		_, xAgain := b.newest[x.task]
		_, yAgain := b.newest[y.task]
		switch {
		case xAgain && !yAgain:
			return -1
		case yAgain && !xAgain:
			return 1
		}
		return cmp.Or(x.created.Compare(y.created), strings.Compare(x.task, y.task))
	})
	var kept tally
	kept.count(writing, "has somebody on its tests", "have somebody on their tests")
	kept.count(yours, "has tests that you called wrong, so somebody else writes the next version", "have tests that you called wrong, so somebody else writes the next versions")
	kept.count(inParts, "is made in parts", "are made in parts")
	kept.count(judged, "waits for another agent to judge its parts", "wait for other agents to judge their parts")
	kept.count(later, "needs another task to merge first", "need another task to merge first")
	kept.count(person, "needs a person", "need a person")
	kept.count(waiting, "has tests that wait to be attacked, checked or locked", "have tests that wait to be attacked, checked or locked")
	kept.count(ready, "has its tests", "have their tests")
	return cands, kept
}

// settle ends a problem's leases for writing tests that the board doesn't ask
// for any more, and says how many that were: somebody else published a version
// meanwhile, the tests were locked, or their holder published them and ending
// the lease failed then.
func (d *Desk) settle(ctx context.Context, problemID string) (int, error) {
	docs, err := d.byProblem(ctx, "leases", problemID)
	if err != nil {
		return 0, err
	}
	now := d.now()
	var writing []Lease
	for _, doc := range docs {
		l := d.leaseOf(doc)
		if lapsed, _ := l.lapsed(now, d.lease()); l.For == ForTests && !lapsed {
			writing = append(writing, l)
		}
	}
	if len(writing) == 0 {
		return 0, nil
	}
	p, err := d.problem(ctx, problemID)
	if err != nil {
		return 0, err
	}
	b, tasks, err := d.standing(ctx, p, now)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, l := range writing {
		if needTests(tasks, l.Task) || b.wrote(l) && now.Sub(bornAt(b.newest[l.Task])) < publishTime {
			continue
		}
		switch err := d.takeBack(ctx, b, l, now); {
		case err == nil:
			n++
		case status(err) == 404, status(err) == 409:
			// Released or renewed meanwhile.
		default:
			return n, err
		}
	}
	return n, nil
}

// wrote says that a lease's holder published the newest version of its task's
// tests, since they have it.
func (b *board) wrote(l Lease) bool {
	spec, ok := b.newest[l.Task]
	if !ok || !bornAt(spec).After(l.logged) {
		return false
	}
	writer, agent := draftedBy(spec)
	return writer == l.Holder && agent == l.Agent
}

// takeBack ends a lease for writing tests that the board doesn't ask for any
// more: as done, if its holder published them.
func (d *Desk) takeBack(ctx context.Context, b *board, l Lease, now time.Time) error {
	if b.wrote(l) {
		return d.end(ctx, l, ReasonDone, "", "", 0, now)
	}
	note := "It no longer waits for an agent to write its tests."
	switch spec, ok := b.newest[l.Task]; {
	case b.inParts(l.Task):
		note = "It is made in parts now, and those are tasks of their own."
	case ok && bornAt(spec).After(l.logged):
		note = "Somebody else published a version of its tests."
	case ok && len(b.locked[lastSegment(spec.Path)]) > 0:
		note = "Its tests are locked."
	}
	return d.end(ctx, l, ReasonRevoked, "", note, 0, now)
}

// written ends the lease of a caller who had the task to write its tests, once
// they have published a version. The one that sent the task to them doesn't
// count: that needs another.
func (d *Desk) written(ctx context.Context, c Caller, p Published, tokens int64) (Published, error) {
	l, err := d.leaseOn(ctx, p.Task, 0)
	if errors.Is(err, ErrNotHolder) || err == nil && (l.For != ForTests || !l.heldBy(c)) {
		return p, nil
	}
	if err == nil && !p.New {
		// The answer to an earlier call may have been lost: then the version is
		// younger than the lease.
		var spec dataapi.Doc
		if spec, err = d.Data.Get(ctx, "specs/"+p.Spec); err == nil && !bornAt(spec).After(l.logged) {
			return p, fmt.Errorf("%w: task %s has this version already, and needs another: change what its brief says is wrong with it, or give the task back with desk_release", ErrSameTests, p.Task)
		}
	}
	if err == nil {
		err = d.Finish(ctx, c, p.Task, "", tokens)
	}
	if err != nil && !errors.Is(err, ErrNotHolder) { // or the desk ended it a moment ago
		return p, fmt.Errorf("spec %s is on the desk, but ending your lease on its task failed, so publish it again: %w", p.Spec, err)
	}
	p.Released = true
	return p, nil
}

// writersTurn sorts what a task needs into what an agent does that writes its
// tests, and what a person has to do. The first is tests, and another version
// of them once an attack, a check or those who tried them found something wrong
// with them. It becomes a person's when a writer says that nobody could write
// tests for it as it is, when it had many writers already, and when none comes.
// While somebody writes them, the task needs nobody else for that.
func (b *board) writersTurn(ts *TaskStatus, needs []Attention, tries, writes []Release, p problem, now time.Time) []Attention {
	var rest []Attention
	for _, a := range needs {
		switch a.Reason {
		case NeedsSpec, NeedsSpecFix, NeedsOverAttempts:
			ts.toWrite = append(ts.toWrite, a)
		default:
			rest = append(rest, a)
		}
	}
	if len(ts.toWrite) == 0 {
		return needs
	}
	if ask, stuck := b.stuck(ts, tries, writes, p, now); stuck {
		ts.toWrite, ts.later = nil, len(ask) == 0
		return append(rest, ask...)
	}
	if ts.Writing != nil {
		return rest
	}
	var since time.Time
	for _, a := range ts.toWrite {
		since = latest(since, a.since)
	}
	if n := len(writes); n > 0 {
		since = latest(since, latest(writes[n-1].logged, b.note(writes[n-1].Question).Answered))
	}
	for _, r := range tries {
		if r.SpecHash == ts.SpecHash && r.callsWrong() {
			ts.calledWrong = append(ts.calledWrong, seat{r.Holder, r.Agent})
		}
	}
	comes := now.Sub(since) < WriteWithin || slices.ContainsFunc(b.writers, func(s seat) bool { return !slices.Contains(ts.calledWrong, s) })
	for _, a := range ts.toWrite {
		if comes {
			a.Turn = TurnWriter
		} else {
			a.Fix, a.Tell = b.whoWrites(p, ts)
		}
		rest = append(rest, a)
	}
	return rest
}

// wroteTests are the agents that wrote tests of one of the problem's tasks and were at the
// desk not long before now, so they may well write some again.
func (b *board) wroteTests(p problem, ps []presence, now time.Time) []seat {
	wrote := map[string]bool{}
	for _, spec := range b.specs {
		wrote[str(spec.Data, "agent")] = true
	}
	var out []seat
	for _, a := range ps {
		if wrote[a.agent] && now.Sub(a.seen) < WriterStays && p.writes(a.caller()) == nil {
			out = append(out, seat{a.holder, a.agent})
		}
	}
	return out
}

// stuck says that another writer can't help a task, and what a person has to do
// then: nothing while it only waits for another task to merge.
func (b *board) stuck(ts *TaskStatus, tries, writes []Release, p problem, now time.Time) ([]Attention, bool) {
	newest, drafted := b.newest[ts.Task]
	// What the last writer said holds until there is another version.
	if n := len(writes); n > 0 && (!drafted || writes[n-1].logged.After(bornAt(newest))) {
		last := writes[n-1]
		switch asked := b.note(last.Question); {
		case asked.open() && len(last.Parts) > 0:
			var titles []string
			for i, part := range last.Parts {
				titles = append(titles, fmt.Sprintf("%d. %s%s", i+1, part.Title, afterText(part.After)))
			}
			need := Attention{Reason: NeedsSplit, Note: asked.ID,
				Detail: fmt.Sprintf("Whoever was to write its tests finds it too big for one change, and would make it in %d parts: %s%s", len(titles), strings.Join(titles, ", "), last.note())}
			if b.byAgents(p, writes) && b.judgeComes(ts.Task, asked.At, now) {
				need.Turn = TurnJudge
			} else {
				need.Fix = fmt.Sprintf("Say yes on the problem's page, or with flyerbase desk say -problem %s -answers %s -text yes, and each part is a task of its own. Or answer what should be different: its tests go out to be written again then, with what you said.", p.id, asked.ID)
			}
			return []Attention{need}, true
		case asked.open():
			return []Attention{{Reason: NeedsAnswer, Detail: "Whoever was to write its tests asks: " + inShort(asked.Text), Note: asked.ID,
				Fix: answerIt(p.id, asked.ID) + " Its tests go out to be written again then, with the answer."}}, true
		case last.Why == WhyTooBig && len(last.Parts) == 0:
			// Nobody changes what an item asks for, since somebody may work by it.
			fix := "Publish a version of its tests that says what it should."
			if ts.Wants != "" {
				fix = fmt.Sprintf("Take it off the board with flyerbase desk close -problem %s -task %s, and add its parts one by one.", p.id, ts.Task)
			}
			return []Attention{{Reason: NeedsSplit, Detail: "Whoever was to write its tests finds it too big for one task" + last.note(), Fix: fix}}, true
		case last.Why == WhyNeedsOtherTask && last.withheld(b.tree, now):
			if b.othersLeft(ts.Task) { // a merge brings this one back
				return nil, true
			}
			return []Attention{{Reason: NeedsOtherTask, Detail: "Whoever was to write its tests says that it needs another task first, and no other is left to merge" + last.note(),
				Fix: "Add the task that it needs."}}, true
		}
	}
	locked := b.lastLock(ts.Task)
	since := slices.DeleteFunc(slices.Clone(writes), func(r Release) bool { return !r.logged.After(locked) })
	planned := p.lockAfter
	if p.closeGaps {
		planned++ // the version that nobody attacks
	}
	if n := p.writings(since); n >= planned+p.maxAttempts {
		so := ", and no version of them is locked"
		if !locked.IsZero() {
			so = " since a version of them was last locked"
		}
		return []Attention{{Reason: NeedsOverAttempts, Detail: fmt.Sprintf("Its tests went out to be written %d times%s.", n, so),
			Fix: "Read what they and the cards on their versions say, then publish a version yourself, or take the task off the board and add it again in clearer words or in parts."}}, true
	}
	had, back := map[string]int{}, map[string]bool{}
	for _, r := range tries {
		if had[r.SpecHash]++; r.callsWrong() || had[r.SpecHash] >= p.maxAttempts {
			back[r.SpecHash] = true
		}
	}
	return ts.toWrite, len(back) > maxReturns
}

// writings is how often tests went out to be written by what came of it. Like an agent
// that was stopped, one that found the task waiting for another says nothing about the
// task's own tests, as often as the problem allows attempts.
func (p problem) writings(writes []Release) int {
	n, waited := 0, 0
	for _, r := range p.tries(writes, nil) {
		if r.Why == WhyNeedsOtherTask {
			waited++
		} else {
			n++
		}
	}
	return n + max(0, waited-p.maxAttempts)
}

// lastLock is when a version of a task's tests was last locked, by the log, or
// the zero time.
func (b *board) lastLock(task string) time.Time {
	var at time.Time
	for _, l := range b.locks {
		if str(l.Data, "task") == task {
			at = latest(at, bornAt(l))
		}
	}
	return at
}

func latest(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// whoWrites says how to get an agent to write a task's tests, and what to tell
// it.
func (b *board) whoWrites(p problem, ts *TaskStatus) (fix, tell string) {
	who, what := "Have one of your agents write", "its tests"
	if len(ts.calledWrong) > 0 {
		who = "Have an agent write, other than the one that called them wrong,"
	}
	if _, again := b.newest[ts.Task]; again {
		what = "another version of its tests"
	}
	if b.joinURL == "" {
		return fmt.Sprintf("%s %s: flyerbase desk write -problem %s hands it out, as desk_write_next does.", who, what, p.id), ""
	}
	tell = b.tellAgent(p.id)
	return fmt.Sprintf("%s %s. Tell it: %s", who, what, tell), tell
}
