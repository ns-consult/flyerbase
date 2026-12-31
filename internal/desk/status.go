package desk

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/problems"
	"github.com/ns-consult/flyerbase/internal/query"
)

// The status feed (#364): what each task of a problem is doing and what
// needs a person, as data that every screen and the CLI read alike, so
// none of them works it out on its own.

// A task's state on the map.
const (
	StateNoLock   = "waiting-for-lock" // none of its specs is locked yet
	StateOpen     = "open"             // on the desk for whoever asks next
	StateLeased   = "leased"           // someone holds a live lease on it
	StateChecking = "checking"         // a hand-in waits for its verdict
	StateVerified = "verified"         // a hand-in passed the checker
	StateInParts  = "in-parts"         // it is made in parts, and those aren't all done
	StateMerged   = "merged"           // the task is done
	StateClosed   = "closed"           // the task was closed without being done
)

// States are a task's states, in the order a map shows them.
var States = []string{StateNoLock, StateOpen, StateLeased, StateChecking, StateVerified, StateInParts, StateMerged, StateClosed}

// Seat kinds: whose work an attempt is.
const (
	SeatHouse  = "house"  // one of the problem's house agents, as itself
	SeatOwn    = "own"    // an agent a person connected, working for them
	SeatPerson = "person" // a person, with no agent
)

// Why a task needs somebody. Those that a new version of its tests would fix
// are a writer's to do (TurnWriter), for as long as one comes: NeedsSpec,
// NeedsSpecFix and NeedsOverAttempts. The others need a person.
const (
	// NeedsSpec: nobody has drafted a spec for the task, or the card on its
	// newest spec says it can't be locked.
	NeedsSpec = "no-spec"
	// NeedsAttack: no agent has attacked its newest spec within AttackWithin,
	// is on it now or comes to it next, and the checker writes no card before one
	// has. A problem whose house agents don't attack specs needs a person who sends
	// theirs.
	NeedsAttack = "attack-waiting"
	// NeedsLock: the card on its newest spec says it can be locked, and it
	// waits for a person to lock it.
	NeedsLock = "lock-waiting"
	// NeedsSpecFix: an attempt gave the task back saying its locked spec
	// seems wrong, so the desk doesn't hand it out.
	NeedsSpecFix = "spec-seems-wrong"
	// NeedsOverAttempts: its locked spec has had the problem's
	// maxAttempts, so the desk doesn't hand it out.
	NeedsOverAttempts = "over-attempts"
	// NeedsSplit: an attempt gave the task back as too big, so the desk
	// doesn't offer it to whoever did again, or whoever was to write its tests
	// did, so it offers that to nobody. If they named the parts that they would
	// make it in, a yes to the question that this has is enough.
	NeedsSplit = "too-big"
	// NeedsOtherTask: an attempt, or whoever was to write its tests, gave the
	// task back because it needs another one first, and no other is left that
	// could still merge.
	NeedsOtherTask = "needs-other-task"
	// NeedsAnswer: whoever was to write its tests can't tell what the task asks
	// for. They asked, and nobody has answered yet.
	NeedsAnswer = "unclear"
	// NeedsMerge: a hand-in on its locked spec passed the checker, and its
	// pull request hasn't merged yet.
	NeedsMerge = "merge-waiting"
	// NeedsLook: a member's change passed the checker, and stays off the
	// problem's branch until the problem's owner has looked at it.
	NeedsLook = "look-waiting"
	// NeedsFaultWeighed: an agent has shown that a change lets something through that
	// should be refused. It stays off the problem's branch and out of a release until a
	// second agent or an owner of the problem has weighed that.
	NeedsFaultWeighed = "fault-waiting"
	// NeedsReply: an agent asks something about the task, or about the problem
	// as a whole, and nobody has answered yet.
	NeedsReply = "question"
)

// AttackWithin is how long a new spec waits for its first attack, or for
// another where the problem's rules want one, before its task needs a person:
// time enough for a house agent to attack a few.
const AttackWithin = 15 * time.Minute

// Why a whole problem needs a person.
const (
	// NeedsBudgetLow: the problem's attempts have spent LowBudget percent
	// of its budget, or the forecast says the tasks left take more than
	// is left of it.
	NeedsBudgetLow = "budget-low"
	// NeedsBudgetSpent: they have spent all of it, so the desk gives out
	// no new work.
	NeedsBudgetSpent = "budget-spent"
	// NeedsRelease: work that passed collects on the problem's branch, and
	// waits for a person to release it to the main one, or for the problem's
	// owner to approve that, where a job in the repository does it then.
	NeedsRelease = "release-waiting"
	// NeedsBranch: something that passed didn't get on that branch within
	// BranchWithin, or something turned down didn't get off it, or what the
	// owner approved didn't get to the main one, so whatever does that may have
	// stopped.
	NeedsBranch = "branch-late"
)

// BranchWithin is how long the problem's branch may take to follow what passed
// and what was turned down, and the main one to follow what was approved: time
// enough to test it with each change left out in turn, when it fails its checks
// with all of them.
const BranchWithin = 4 * time.Hour

// LowBudget is the share of its budget, in percent, that a problem has
// spent when the feed says its budget runs low.
const LowBudget = 80

// Status is a problem's status feed.
type Status struct {
	Problem    string `json:"problem"`
	Title      string `json:"title"`
	Visibility string `json:"visibility"`
	// MaxAttempts is how many attempts a task's locked spec gets before the
	// desk stops handing the task out.
	MaxAttempts int `json:"maxAttempts"`
	// LockAfterAttacks is set where the problem's rules lock its tasks'
	// tests: once an attack finds nothing that gets past them, or after that
	// many attacks at most. CloseGaps says that they then lock the version that
	// follows the last one, and that nobody attacks it.
	LockAfterAttacks int  `json:"lockAfterAttacks,omitempty"`
	CloseGaps        bool `json:"closeGaps,omitempty"`
	// Branch is the branch that the problem's hand-ins collect on until a
	// release takes them to the main one, if it has one: what is merged is on
	// that branch, and the tasks that a release took further say so (Changes).
	Branch string `json:"branch,omitempty"`
	// Untested says that its items go out without locked tests, so that there is no
	// stage before the work itself.
	Untested bool `json:"untested,omitempty"`
	// HoldMembers says that members' changes wait for the owner's yes before they go
	// on that branch.
	HoldMembers bool `json:"holdMembers,omitempty"`
	// Epics are the larger goals that the problem's owner groups its tasks under, if
	// they do, in the owner's order, with the tasks that its file names. One of
	// those may not be on the desk yet.
	Epics []problems.Epic `json:"epics,omitempty"`
	// Counts are how many tasks are in each state, every state listed, and
	// NeedYou how many tasks need a person. One that waits for an agent to
	// write its tests doesn't.
	Counts  map[string]int `json:"counts"`
	NeedYou int            `json:"needYou"`
	// Tokens is what all its tasks took so far, by the agents' own counts, and
	// Budget what its owner lets them spend, if
	// they set a limit: once Tokens reaches it, the desk gives out no new
	// work. Untold is how many pieces of work ended without a count, so that
	// they took more than Tokens says.
	Tokens int64 `json:"tokens"`
	Untold int   `json:"untold,omitempty"`
	Budget int64 `json:"budget,omitempty"`
	// BudgetPer is "day", "week" or "month" where the budget renews. BudgetSpent
	// counts against it then, and not Tokens: what goes on, and what ended in the 24
	// hours, 7 days or 30 days before At. BudgetFreeAt is when there is room again, if
	// that has reached the budget and nobody takes any more. It is missing while what
	// goes on has taken all of it.
	BudgetPer    string    `json:"budgetPer,omitempty"`
	BudgetSpent  int64     `json:"budgetSpent,omitempty"`
	BudgetFreeAt time.Time `json:"budgetFreeAt,omitzero"`
	// BudgetCounts is "owner" where only the work of the owner, their agents and the
	// house agents counts against the budget. BudgetSpent is what does then, also if
	// the budget doesn't renew, and Tokens has what members' agents took too.
	BudgetCounts string `json:"budgetCounts,omitempty"`
	// Attention says why the problem as a whole needs a person, when it
	// does: its budget, while it has tasks left, a release, or a question that
	// isn't about one task. NeedYou counts tasks only.
	Attention []Attention `json:"attention,omitempty"`
	// Forecast is when the tasks left might be done, and what they might
	// take.
	Forecast Forecast `json:"forecast"`
	// Summary is where the problem stands, in the newest summary from one
	// of its house agents, with who wrote it and when.
	Summary *Summary `json:"summary,omitempty"`
	// Checking is what the checker is on right now, as the live feed has it, and Checks
	// all of that.
	Checking *Checking  `json:"checking,omitempty"`
	Checks   []Checking `json:"checks,omitempty"`
	// Agents say where each of the problem's agents is, the one that was at
	// the desk last first.
	Agents []AgentStatus `json:"agents,omitempty"`
	// Notes are what people and agents said on the problem's board, newest
	// first: the newest of them, and every question that is open.
	Notes []Note `json:"notes,omitempty"`
	// Live is where to listen to the problem's live feed (feed.go), relative
	// to the desk's address, on a desk that streams it.
	Live string `json:"live,omitempty"`
	// Matters are the few tasks that a person's eyes are worth the most on.
	Matters []Matter `json:"matters,omitempty"`
	// Tasks are the problem's tasks, oldest first.
	Tasks []TaskStatus `json:"tasks"`
	// At is when the desk read it.
	At time.Time `json:"at"`
}

// TaskStatus is one task in the status feed.
type TaskStatus struct {
	Task  string `json:"task"`
	Title string `json:"title"`
	// Wants is what the task is for, in the words of whoever asked for it. One
	// that was published with its tests has none.
	Wants string `json:"wants,omitempty"`
	// Status is the task's own, open, done or closed, and State where it
	// stands on the map.
	Status string `json:"status"`
	State  string `json:"state"`
	// Area is the label its spec groups it under: its locked spec's, or
	// its newest spec's while none is locked.
	Area string `json:"area,omitempty"`
	// Epic is the name of the epic that it belongs to, if it has one. A part of an
	// item goes with that, unless the problem's file puts it in another epic.
	Epic string `json:"epic,omitempty"`
	// Spec and SpecHash are the spec its newest lock names, and Gap what its
	// tests were known to let through when it was locked, if anything.
	Spec     string `json:"spec,omitempty"`
	SpecHash string `json:"specHash,omitempty"`
	Gap      *Gap   `json:"gap,omitempty"`
	// AddsTo are the hashes of the versions that this one only adds tests to, the
	// newest first. What was turned down after it had passed one of them doesn't
	// pass this one either.
	AddsTo []string `json:"addsTo,omitempty"`
	// LockedAfterAttacks is set where the problem's rules locked that spec
	// and not a person: how many attacks its task's tests had had by then.
	LockedAfterAttacks int `json:"lockedAfterAttacks,omitempty"`
	// Agreed is how many times two agents have agreed on more tests since a person
	// or an attack last led to a lock. The rules locked each of those as well, on
	// top of the version before, and sent the change back that failed them.
	Agreed int `json:"agreed,omitempty"`
	// Holder is who makes its change, and Attempts how that went for those
	// who had it before.
	Holder   *Holder   `json:"holder,omitempty"`
	Attempts []Attempt `json:"attempts,omitempty"`
	// Writing is who writes its tests, and Writes how that went for those who
	// had them before. A task has one of them or a Holder, not both.
	Writing *Holder   `json:"writing,omitempty"`
	Writes  []Attempt `json:"writes,omitempty"`
	// Angles are how people would break it, the oldest first, with what came of each.
	Angles []Angle `json:"angles,omitempty"`
	// TriesNext is the kind of work whose agent would try the next one, WorkAttack or
	// WorkRead. Without it nobody does any more, and the desk takes none.
	TriesNext string `json:"triesNext,omitempty"`
	// PartOf is the item that it is a part of, if that was too big for one change,
	// and After the other parts of it that come first. WaitsFor are those that aren't
	// done yet, and so keep everyone from working on it: of its own, and of the
	// item's if that is a part as well.
	PartOf   string   `json:"partOf,omitempty"`
	After    []string `json:"after,omitempty"`
	WaitsFor []string `json:"waitsFor,omitempty"`
	// Parts are the tasks that it is made in, in their order. Nobody works on it
	// itself then, and it is merged, and released, once all of them are. Split is who
	// named them and who said yes, or how it would be made in parts while it waits for
	// that yes.
	Parts []string `json:"parts,omitempty"`
	Split *Split   `json:"split,omitempty"`
	// StartsFrom is the hand-in that whoever takes the task starts from: it
	// passed, and only stopped merging since, or broke something on the
	// problem's branch. Nothing on the task has passed after that, or been
	// turned down.
	StartsFrom string `json:"startsFrom,omitempty"`
	// Tokens is what its attempts, its tests, the attacks on those and the
	// readings of its changes took, by the agents' own counts, the holder's so
	// far included. Untold is how many of them ended without a count.
	Tokens int64 `json:"tokens,omitempty"`
	Untold int   `json:"untold,omitempty"`
	// DoneAt is when a verified or merged task was done: when a hand-in on
	// its locked spec first passed the checker.
	DoneAt time.Time `json:"doneAt,omitzero"`
	// Hold is why a task's change waits: whose work it is, or what it lets through.
	// The problem's owner can let it on the problem's branch, and Admitted is their yes.
	Hold     *Hold     `json:"hold,omitempty"`
	Admitted *Approved `json:"admitted,omitempty"`
	// Approved is the yes of the problem's owner to a release with the change that
	// it is done with, and Released where a release took that to the main branch,
	// where the problem's hand-ins collect on another one first. Held says why none
	// takes an approved one yet.
	Approved *Approved `json:"approved,omitempty"`
	Held     string    `json:"held,omitempty"`
	Released *Released `json:"released,omitempty"`
	// Attention says why the task needs somebody, when it does: an agent
	// whose turn it is, or a person. Its state stays what it is: a task can be
	// open and need a person at once. What somebody is on isn't there.
	Attention []Attention `json:"attention,omitempty"`

	// toWrite is what is wrong with its tests that a new version fixes, while
	// somebody writes one as well as before, and calledWrong who said that the
	// locked ones are. Later says that whoever was to write them needs another
	// task to merge first, or that other parts of its item have to.
	toWrite     []Attention
	calledWrong []seat
	later       bool
	// costs are what Tokens adds up.
	costs []cost

	created time.Time
	// madeBy is who said yes to its item's parts, if it is one.
	madeBy *Decision
	// passing is the hand-in that a verified or merged task was done with, and
	// verdict the checker's on it, if one counts.
	passing *dataapi.Doc
	verdict verdict
	// beat is when whoever has it last sent a heartbeat.
	beat time.Time
	// by is who moved it to where it stands, if the records say, and at
	// when: its last move in the live feed.
	by *Mover
	at time.Time
}

// Released is the commit of the main branch that a release brought a task's
// work in with, and when.
type Released struct {
	Commit string    `json:"commit"`
	At     time.Time `json:"at,omitzero"`
}

// Gap is the wrong fixes that pass a spec's tests, and were known when it was
// locked. Only a review of the pull request stops one like them.
type Gap struct {
	// By is the person who locked the spec, and Why their reason to accept
	// the fakes. Where the problem's rules locked it, By is empty.
	By  string `json:"by,omitempty"`
	Why string `json:"why"`
	// Card is the lock card with the fakes and their patches. A fake has no
	// name here while the board can't read that card.
	Card  string        `json:"card"`
	Fakes []PassingFake `json:"fakes"`
}

// Holder is who holds a task's live lease.
type Holder struct {
	Holder string `json:"holder"`
	Agent  string `json:"agent,omitempty"`
	Model  string `json:"model,omitempty"`
	Seat   string `json:"seat"`
	// Since is when they took the lease, ExpiresAt when it lapses without
	// another heartbeat and HoldEndsAt when it lapses whatever happens.
	Since      time.Time `json:"since"`
	ExpiresAt  time.Time `json:"expiresAt"`
	HoldEndsAt time.Time `json:"holdEndsAt"`
	// Doing is what they said at their last heartbeat, and Tokens what
	// they said they had spent so far.
	Doing  string `json:"doing,omitempty"`
	Tokens int64  `json:"tokens,omitempty"`
}

// Attempt is one ended lease on a task, with its hand-in when the reader
// may see it.
type Attempt struct {
	Holder   string    `json:"holder"`
	Agent    string    `json:"agent,omitempty"`
	Model    string    `json:"model,omitempty"`
	Seat     string    `json:"seat"`
	SpecHash string    `json:"specHash,omitempty"`
	Started  time.Time `json:"started,omitzero"`
	Ended    time.Time `json:"ended,omitzero"`
	// Outcome is how the lease ended, done (handed in), gave-up, expired or
	// revoked, and Why and Note what the holder said when it ended.
	Outcome string `json:"outcome"`
	Why     string `json:"why,omitempty"`
	Note    string `json:"note,omitempty"`
	// Question is the note on the board that asks what the task means, if the
	// holder gave it back as unclear.
	Question string `json:"question,omitempty"`
	// Upheld is who said since that the tests are right, if it called them wrong.
	Upheld *Upheld `json:"upheld,omitempty"`
	// Tokens is what the attempt spent, by its holder's own count.
	Tokens int64 `json:"tokens,omitempty"`
	// Handin is the hand-in's document id and Patch its pull request.
	// Verdict is the checker's outcome, pass or fail, and empty while it
	// checks.
	Handin   string `json:"handin,omitempty"`
	Patch    string `json:"patch,omitempty"`
	Verdict  string `json:"verdict,omitempty"`
	Verified bool   `json:"verified,omitempty"`
	// Rejected says who turned it down after it had passed, which commit
	// reverted it after it merged, which one it conflicts with instead of
	// merging, or what fails with it: it is verified, and doesn't count any
	// more.
	Rejected *Rejected `json:"rejected,omitempty"`
	// Failed are the checks it didn't pass.
	Failed []FailedCheck `json:"failed,omitempty"`
	// Readings are what agents found that read its change after it had passed.
	Readings []Reading `json:"readings,omitempty"`
}

// FailedCheck is a check that a hand-in didn't pass, and why, as the
// checker put it.
type FailedCheck struct {
	Check  string `json:"check"`
	Detail string `json:"detail,omitempty"`
}

func (f FailedCheck) String() string {
	if f.Detail == "" {
		return f.Check
	}
	return f.Check + ": " + f.Detail
}

// Whose turn it is where a task needs an agent, and no person.
const (
	// TurnWriter: one that writes its tests takes it from here. desk_write_next hands
	// it out.
	TurnWriter = "writer"
	// TurnJudge: one says whether to make it in the parts that another one named.
	// desk_work_next hands them out.
	TurnJudge = "judge"
)

// Attention is why a task needs somebody, and what would fix it.
type Attention struct {
	Reason string `json:"reason"`
	// Turn is TurnWriter or TurnJudge while an agent may still come and fix it.
	// Without it, it needs a person.
	Turn   string `json:"turn,omitempty"`
	Detail string `json:"detail"`
	Fix    string `json:"fix,omitempty"`
	// Tell is what to tell an agent, word for word, when the fix is to have
	// one do something. The fix has it too.
	Tell string `json:"tell,omitempty"`
	// Note is the question that waits for an answer, by its id among the
	// problem's notes.
	Note string `json:"note,omitempty"`
	// Pull is the pull request that the task waits for a person to merge,
	// ReadFirst the places in its new code where they start reading, and
	// Coverage how much of that code the tests run, if the checker found out.
	Pull      string             `json:"pull,omitempty"`
	ReadFirst []Place            `json:"readFirst,omitempty"`
	Coverage  *problems.Coverage `json:"coverage,omitempty"`

	since time.Time // when it came up, by the log
	spec  string    // the version of the tests that waits for an attack
}

// forPerson says that a task needs a person, for one of these reasons if there
// are any, or for whichever.
func (ts TaskStatus) forPerson(reasons ...string) bool {
	return slices.ContainsFunc(ts.Attention, func(a Attention) bool {
		return a.Turn == "" && (len(reasons) == 0 || slices.Contains(reasons, a.Reason))
	})
}

// Needs are the reasons that a task needs a person, each one once, and whose turn it
// is if an agent may still come (TurnWriter, TurnJudge).
func (ts TaskStatus) Needs() (reasons []string, turn string) {
	for _, a := range ts.Attention {
		switch {
		case a.Turn != "":
			turn = a.Turn
		case !slices.Contains(reasons, a.Reason):
			reasons = append(reasons, a.Reason)
		}
	}
	return reasons, turn
}

// Place is a place in a pull request that a reviewer reads first, as the
// checker's verdict names it.
type Place struct {
	problems.Place
	// Link opens the pull request's diff there. Only one on github.com has it.
	Link string `json:"link,omitempty"`
}

// Status is a problem's status feed for c, whose credentials as carries.
// The problem is read with those, so the rules decide who reads its feed:
// its owner, members and agents, and anyone for a public problem. The rest
// is listed with the desk's own, since those rules look at the problem and
// a rule that looks at another document can't filter a query. So the feed
// follows the hand-in and verdict rules itself: a hand-in, its pull request
// and its verdict show only once the checker verified it, or to whoever
// made it. A failing verdict stays with its author.
func (d *Desk) Status(ctx context.Context, as Client, c Caller, problemID string) (Status, error) {
	pd, err := as.Get(ctx, "problems/"+problemID)
	if err != nil {
		return Status{}, err
	}
	p, now := problemOf(problemID, pd.Data), d.now()
	b, tasks, agents, err := d.standingFor(ctx, c, p, now)
	if err != nil {
		return Status{}, err
	}
	st := Status{Problem: problemID, Title: str(pd.Data, "title"), Visibility: cmp.Or(str(pd.Data, "visibility"), "members"),
		MaxAttempts: p.maxAttempts, LockAfterAttacks: p.lockAfter, CloseGaps: p.closeGaps, Branch: p.branch, HoldMembers: p.holdMembers, Untested: p.untested, Epics: p.epics, Tokens: tokensOn(tasks), Budget: p.budget, Counts: map[string]int{}, Agents: agents, Notes: withoutAngles(b.notes), Tasks: tasks, At: now}
	for _, s := range States {
		st.Counts[s] = 0
	}
	for _, ts := range tasks {
		if s := ts.Split; s != nil && ts.waitsForYes(s.Question) {
			s.MayAgree = p.works(c) && p.agrees(c, s.Holder) == nil
		}
		st.Untold += ts.Untold
		st.Counts[ts.State]++
		if ts.forPerson() {
			st.NeedYou++
		}
	}
	st.Forecast = forecast(st.Tasks, now)
	var budget []Attention
	costs := costsOn(tasks)
	counts := inAll(p.counting(costs, now))
	if p.ownerCounts {
		st.BudgetCounts, st.BudgetSpent = problems.CountsOwner, counts
	}
	switch {
	case p.budgetPer != "": // which renews without a person
		st.BudgetPer, st.BudgetSpent, st.BudgetFreeAt = p.budgetPer, counts, p.freeAt(costs, now)
	case p.ownerCounts: // nobody can say how much of what is left members will take
		budget = budgetAttention(counts, p.budget, Forecast{Left: st.Forecast.Left})
	default:
		budget = budgetAttention(st.Tokens, p.budget, st.Forecast)
	}
	st.Attention = slices.Concat(budget, b.branchAttention(p, tasks, now), b.asked(p.id, ""))
	st.Matters = b.matters(p, tasks)
	if st.Summary, err = d.summary(ctx, p); err != nil {
		return Status{}, err
	}
	f, err := d.Feed(ctx, problemID)
	if err != nil {
		return Status{}, err
	}
	st.Checking, st.Checks = f.Checking, ChecksOf(f.Checking, f.Checks)
	return st, nil
}

// taskStatuses are where the tasks on a problem's board stand at now, oldest
// first, as c may see them, and where its agents are. It reads with the
// desk's Data credentials.
func (d *Desk) taskStatuses(ctx context.Context, c Caller, p problem, b *board, now time.Time) ([]TaskStatus, []AgentStatus, error) {
	there, err := d.presences(ctx, p)
	if err != nil {
		return nil, nil, err
	}
	b.attackers, b.readers, b.judges, b.splitters = having(there, now, DoingAttack), having(there, now, DoingRead), having(there, now, DoingJudge), having(there, now, DoingSplit)
	b.writers = append(p.awaiting(there, now), b.wroteTests(p, there, now)...)
	for _, a := range there {
		if c := a.caller(); a.mayAttackNext(now) {
			b.next = append(b.next, Assistant{Agent: c.Agent, Person: c.Person, Model: c.Model})
		}
	}
	var docs [2][]dataapi.Doc
	for i, collection := range []string{"leases", "releases"} {
		if docs[i], err = d.byProblem(ctx, collection, p.id); err != nil {
			return nil, nil, err
		}
	}
	// After the releases, so that every question that one of those asks is there.
	if b.notes, err = d.notes(ctx, p.id); err != nil {
		return nil, nil, err
	}
	if b.readings, err = d.readings(ctx, b, p.id); err != nil {
		return nil, nil, err
	}
	angles, err := d.angleNotes(ctx, p.id)
	if err != nil {
		return nil, nil, err
	}
	if p.branch != "" {
		if b.approved, b.takenBack, err = d.approvals(ctx, p.id); err != nil {
			return nil, nil, err
		}
		if b.answers, err = d.demoAnswers(ctx, p.id); err != nil {
			return nil, nil, err
		}
		if b.admitted, err = d.admissions(ctx, p.id); err != nil {
			return nil, nil, err
		}
	}
	handins, verdicts, err := d.handins(ctx, p.id)
	if err != nil {
		return nil, nil, err
	}
	b.notMeant = notMeant(b.answers, handins)
	held, leases := map[string]Lease{}, map[string][]Lease{}
	for _, doc := range docs[0] {
		l := d.leaseOf(doc)
		leases[l.Task] = append(leases[l.Task], l)
		// A lapsed lease's task is free: Next would hand it out. A lease
		// never runs past its maximum hold, so it says itself when it
		// lapses, whatever limits this process has: the checker has none.
		if now.Before(l.ExpiresAt) {
			held[l.Task] = l
			if l.For == ForTests {
				b.writers = append(b.writers, seat{l.Holder, l.Agent})
			}
		}
	}
	// How it went for those who made a task's change, and for those who wrote
	// its tests.
	ended := make([]Release, len(docs[1]))
	for i, doc := range docs[1] {
		ended[i] = releaseOf(doc)
	}
	if err := d.uphold(ctx, p.id, ended); err != nil {
		return nil, nil, err
	}
	releases, writes := map[string][]Release{}, map[string][]Release{}
	for _, r := range ended {
		if len(r.Parts) > 0 && b.decided == nil {
			if b.decided, err = d.decisions(ctx, p.id); err != nil {
				return nil, nil, err
			}
		}
		of := releases
		if r.For == ForTests {
			of = writes
		}
		of[r.Task] = append(of[r.Task], r)
	}

	attacks := map[string][]dataapi.Doc{} // of all versions of a task's tests
	for _, on := range b.attacks {
		for _, a := range on {
			attacks[str(a.Data, "task")] = append(attacks[str(a.Data, "task")], a)
		}
	}

	out := make([]TaskStatus, 0, len(b.tasks))
	locks := newestLocks(b.locks)
	for id, t := range b.tasks {
		ts := TaskStatus{Task: id, Title: str(t.Data, "title"), Wants: str(t.Data, "wants"), Status: str(t.Data, "status"), created: taskCreated(t)}
		spec, ok := b.newest[id]
		lock, locked := locks[id]
		if locked {
			ts.Spec, ts.SpecHash, ts.Gap = str(lock.Data, "spec"), str(lock.Data, "specHash"), b.gap(lock)
			var under dataapi.Doc
			under, ts.Agreed = foundation(b.locks, id)
			ts.LockedAfterAttacks = lockAttacks(under.Data)
			spec, ok = b.specs[ts.Spec]
			for at, more := b.specs[str(spec.Data, "adds")]; more; at, more = b.specs[str(at.Data, "adds")] {
				ts.AddsTo = append(ts.AddsTo, str(at.Data, "hash"))
			}
		}
		if !locked {
			ts.SpecHash = p.untestedHash(t)
		}
		if ok {
			ts.Area = areaOf(spec)
		}
		if l, ok := held[id]; ok {
			h := &Holder{Holder: l.Holder, Agent: l.Agent, Model: l.Model, Seat: seatOf(l.Holder, l.Agent),
				Since: l.ClaimedAt, ExpiresAt: l.ExpiresAt, HoldEndsAt: l.HoldEndsAt, Doing: l.Note, Tokens: l.Tokens}
			if ts.beat = l.beatAt; l.For == ForTests {
				ts.Writing = h
			} else {
				ts.Holder = h
			}
		}
		ts.Attempts, ts.Writes = attempts(releases[id], handins[id], verdicts, c), attempts(writes[id], nil, nil, c)
		for i, a := range ts.Attempts {
			ts.Attempts[i].Readings = b.readings[a.Handin]
		}
		// The same count as Next's, so the feed says the budget is spent
		// when the desk does: a lapsed lease's tokens count until its
		// release shows, and then only the release's.
		ended := slices.Concat(releases[id], writes[id])
		judging, silent := deciding(b.decided, id)
		ts.costs = slices.Concat(spent(leases[id], ended), attacking(attacks[id]), reading(b.readings, id), judging)
		ts.Tokens = inAll(ts.costs)
		ts.Untold = untold(ended, attacks[id], b.readings, id) + silent
		ts.State = ts.state(handins[id], verdicts)
		if ts.PartOf, ts.After = str(t.Data, "partOf"), strs(t.Data, "after"); ts.PartOf != "" {
			ts.madeBy = b.madeBy(id)
		}
		if ts.Status == "open" {
			ts.WaitsFor = b.waitsFor(id)
		}
		if b.inParts(id) {
			ts.Parts, ts.State = b.parts[id], StateInParts
			if b.over(id) {
				ts.State = StateMerged
			}
		}
		ts.DoneAt = doneAt(ts, handins[id], verdicts)
		if ts.Status == "open" && ts.State != StateVerified {
			ts.StartsFrom = startsFrom(ts.SpecHash, handins[id], verdicts)
		}
		switch ts.State {
		case StateOpen, StateNoLock:
			if len(ts.WaitsFor) > 0 {
				ts.later = true
				break
			}
			tries := p.tries(releases[id], verdicts)
			if ts.Attention = b.attention(ts, tries, p, now); locked || !p.untested {
				ts.Attention = b.writersTurn(&ts, ts.Attention, tries, writes[id], p, now)
			}
		case StateVerified:
			ts.passing, ts.verdict = passing(ts.SpecHash, handins[id], verdicts)
			// Nobody merges one by one into a branch that collects them.
			if p.branch == "" {
				ts.Attention = toMerge(ts, p.id)
			}
			if ts.Hold = b.hold(p, ts); ts.Hold != nil {
				ts.Attention = toLetOn(ts, p, now)
			}
		case StateMerged:
			ts.passing, ts.verdict = passing(ts.SpecHash, handins[id], verdicts)
			if c := str(t.Data, "released"); c != "" {
				ts.Released = &Released{Commit: c, At: timeOf(t.Data, "releasedAt")}
			}
			if ts.Hold = b.faults(p, ts); ts.Hold != nil {
				ts.Attention = toWeigh(ts, p, now)
			}
		}
		ts.Split = b.splitOf(p, ts, writes[id])
		if ts.passing != nil {
			ts.Approved, ts.Admitted = b.approved[lastSegment(ts.passing.Path)], b.letOn(lastSegment(ts.passing.Path))
			ts.Held = b.held(id, lastSegment(ts.passing.Path))
		}
		if ts.State != StateClosed { // what an agent wants to know about that can wait
			for _, q := range b.asked(p.id, id) {
				if !slices.ContainsFunc(ts.Attention, func(a Attention) bool { return a.Note == q.Note }) {
					ts.Attention = append(ts.Attention, q)
				}
			}
		}
		ts.TriesNext = b.triesNext(p, ts)
		ts.Angles = b.anglesOn(ts, angles[id])
		ts.by, ts.at = ts.lastMove(p, t, spec, lock, releases[id], handins[id], verdicts)
		out = append(out, ts)
	}
	slices.SortFunc(out, func(x, y TaskStatus) int {
		return cmp.Or(x.created.Compare(y.created), strings.Compare(x.Task, y.Task))
	})
	gather(out)
	inEpics(out, p.epics)
	return out, agents(p.id, there, out, now), nil
}

// verdict is what the checker said of a hand-in: pass or fail, when, and
// the checks it failed. A hand-in that waits for its verdict has the zero
// verdict.
type verdict struct {
	outcome string
	at      time.Time
	failed  []FailedCheck
	// body is the whole verdict, as the checker wrote it.
	body string
	// rejected says why a hand-in that passed doesn't count any more.
	rejected *Rejected
}

func verdictOf(doc dataapi.Doc) verdict {
	v := verdict{outcome: str(doc.Data, "outcome"), at: bornAt(doc), body: str(doc.Data, "body")}
	checks, _ := doc.Data["checks"].([]any)
	for _, c := range checks {
		m, _ := c.(map[string]any)
		if passed, _ := m["passed"].(bool); m != nil && !passed {
			v.failed = append(v.failed, FailedCheck{Check: str(m, "name"), Detail: head(str(m, "detail"), maxDetail)})
		}
	}
	return v
}

// maxDetail bounds what the feed and a brief quote of a check, in
// characters: enough for a build error, not a whole log.
const maxDetail = 2000

// head is the first n characters of s, and tail the last n, with an
// ellipsis for what they leave out.
func head(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

func tail(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return "…" + string(r[len(r)-n:])
	}
	return s
}

// handins reads a problem's hand-ins, by task, and what became of each, by
// the hand-in's id: the checker's verdict, and whether a person turned it
// down or its merge was reverted after that.
func (d *Desk) handins(ctx context.Context, problemID string) (byTask map[string][]dataapi.Doc, verdicts map[string]verdict, err error) {
	docs, err := d.byProblem(ctx, "handins", problemID)
	if err != nil {
		return nil, nil, err
	}
	verdictDocs, err := d.byProblem(ctx, "verdicts", problemID)
	if err != nil {
		return nil, nil, err
	}
	byTask, verdicts = map[string][]dataapi.Doc{}, map[string]verdict{}
	for _, doc := range docs {
		byTask[str(doc.Data, "task")] = append(byTask[str(doc.Data, "task")], doc)
	}
	for _, doc := range verdictDocs {
		verdicts[str(doc.Data, "handin")] = verdictOf(doc)
	}
	rejections, err := d.byProblem(ctx, "rejections", problemID)
	if err != nil {
		return nil, nil, err
	}
	for id, r := range rejectedBy(rejections) {
		v := verdicts[id]
		v.rejected = r
		verdicts[id] = v
	}
	return byTask, verdicts, nil
}

// Passed is a hand-in that passed on its task's locked spec, with the
// checker's verdict on it.
type Passed struct {
	Task, Handin, Verdict dataapi.Doc
	// Rejected says why it doesn't count any more, nil while it does.
	Rejected *Rejected
	// Outdated says that newer tests of its task are locked since, so that it
	// doesn't count either.
	Outdated bool
}

// Unmerged lists a problem's hand-ins that passed on tasks that aren't done
// yet, oldest first: their pull requests have yet to merge, or nobody has
// marked the task done since. It reads with the desk's Data credentials, so
// the checker asks it with its own.
func (d *Desk) Unmerged(ctx context.Context, problemID string) ([]Passed, error) {
	return d.passed(ctx, problemID, func(t dataapi.Doc, newest bool) bool { return newest && str(t.Data, "status") == "open" })
}

// Passed lists a problem's hand-ins that passed on tasks that are open, or
// that were marked done since a time, oldest first, as Unmerged does.
func (d *Desk) Passed(ctx context.Context, problemID string, since time.Time) ([]Passed, error) {
	return d.passed(ctx, problemID, func(t dataapi.Doc, newest bool) bool {
		s := str(t.Data, "status")
		return newest && (s == "open" || s == "done" && t.UpdateTime != nil && !t.UpdateTime.Before(since))
	})
}

// Collected lists the hand-ins that passed on a problem whose work collects on a
// branch until a release: on tasks that are open, that are done and not
// released, and that were released since a time. They are oldest first, as in
// Unmerged. Of a task that is done, it also has those that passed tests which newer
// ones have replaced since.
func (d *Desk) Collected(ctx context.Context, problemID string, since time.Time) ([]Passed, error) {
	return d.passed(ctx, problemID, func(t dataapi.Doc, newest bool) bool {
		switch str(t.Data, "status") {
		case "open":
			return newest
		case "done":
			return str(t.Data, "released") == "" || !timeOf(t.Data, "releasedAt").Before(since)
		}
		return false
	})
}

// awaitsRelease says that a task is done with work that is on its problem's
// branch, and that no release has taken from there.
func awaitsRelease(task dataapi.Doc, branch string) bool {
	return str(task.Data, "status") == "done" && branch != "" && str(task.Data, "released") == ""
}

// passed lists a problem's hand-ins that passed and are wanted, by their task and
// whether it was the newest locked version of its tests that they passed.
func (d *Desk) passed(ctx context.Context, problemID string, wanted func(task dataapi.Doc, newest bool) bool) ([]Passed, error) {
	handins, err := d.Data.Query(ctx, query.Query{Collection: "handins", Where: []query.Filter{
		{Field: "problem", Op: "==", Value: problemID}, {Field: "verified", Op: "==", Value: true}}})
	if err != nil || len(handins) == 0 {
		return nil, err
	}
	tasks, err := d.byProblem(ctx, "tasks", problemID)
	if err != nil {
		return nil, err
	}
	locks, err := d.byProblem(ctx, "locks", problemID)
	if err != nil {
		return nil, err
	}
	of, locked := map[string]dataapi.Doc{}, latestLocks(locks)
	for _, t := range tasks {
		of[lastSegment(t.Path)] = t
	}
	var out []Passed
	for _, h := range handins {
		id := str(h.Data, "task")
		t, ok := of[id]
		newest := str(h.Data, "specHash") == locked[id]
		if !ok || !wanted(t, newest) {
			continue
		}
		v, err := d.Data.Get(ctx, "verdicts/"+lastSegment(h.Path))
		if err != nil {
			return nil, err
		}
		out = append(out, Passed{Task: t, Handin: h, Verdict: v, Outdated: !newest})
	}
	if len(out) == 0 {
		return nil, nil
	}
	rejections, err := d.byProblem(ctx, "rejections", problemID)
	if err != nil {
		return nil, err
	}
	no := rejectedBy(rejections)
	for i := range out {
		out[i].Rejected = no[lastSegment(out[i].Handin.Path)]
	}
	slices.SortFunc(out, func(x, y Passed) int {
		return cmp.Or(bornAt(x.Handin).Compare(bornAt(y.Handin)), strings.Compare(x.Handin.Path, y.Handin.Path))
	})
	return out, nil
}

// budgetAttention is what a problem's budget needs, if it has one and
// tasks left: a raise, once its attempts have spent it all, and a look,
// once they have spent LowBudget percent of it or the forecast says the
// tasks left take more than is left. Where the forecast has a range for
// tokens, the fix says what budget covers its high end.
func budgetAttention(spent, budget int64, f Forecast) []Attention {
	if budget <= 0 || f.Left == 0 {
		return nil
	}
	var forecast, cover string
	if f.TokensHigh > 0 {
		forecast = fmt.Sprintf(" The forecast says %s %s to %s more.", tasksLeft(f.Left), grouped(f.TokensLow), grouped(f.TokensHigh))
		if spent+f.TokensHigh > budget {
			cover = fmt.Sprintf(" A budget of %s tokens covers the forecast's high end.", grouped(spent+f.TokensHigh))
		}
	}
	of := fmt.Sprintf("%s tokens of %s.", grouped(spent), grouped(budget))
	switch {
	case spent >= budget:
		return []Attention{{Reason: NeedsBudgetSpent,
			Detail: "The problem has spent its budget: " + of + " The desk gives out no new work; leases already held run on." + forecast,
			Fix:    "Raise the problem's budget to hand out tasks again." + cover}}
	case spent*100 >= budget*LowBudget || f.TokensLow > budget-spent:
		return []Attention{{Reason: NeedsBudgetLow,
			Detail: fmt.Sprintf("The problem has spent %d%% of its budget: %s", spent*100/budget, of) + forecast,
			Fix:    "Raise the problem's budget if the tasks left need more: once it is spent, the desk gives out no new work." + cover}}
	}
	return nil
}

// tasksLeft says how many tasks are left, as the subject of "take".
func tasksLeft(n int) string {
	if n == 1 {
		return "the task left takes"
	}
	return fmt.Sprintf("the %d tasks left take", n)
}

// grouped writes a count with a comma between each three digits.
func grouped(n int64) string {
	s := strconv.FormatInt(n, 10)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// MinForecast is how many tasks have to be done before a problem has a
// forecast: fewer say too little about the rest.
const MinForecast = 3

// Forecast is a range for when a problem's tasks left are done, and for
// the tokens they take, from the tasks done so far.
type Forecast struct {
	// Left is how many tasks aren't done yet: waiting for a lock, open,
	// leased or being checked. Done is how many are verified or merged.
	Left int `json:"left"`
	Done int `json:"done"`
	// Need is how many more tasks have to be done before there is a
	// forecast.
	Need int `json:"need,omitempty"`
	// TokensLow and TokensHigh are Left times the lower and upper quartile
	// of the tokens a done task took, over the done tasks whose attempts
	// counted their tokens.
	TokensLow  int64 `json:"tokensLow,omitempty"`
	TokensHigh int64 `json:"tokensHigh,omitempty"`
	// FinishLow and FinishHigh are when the rest is done if it goes as lately, or if
	// the desk doesn't know how that went, now plus Left times what one task
	// took so far, by pace: less and more of it, by how little the done ones say.
	FinishLow  time.Time `json:"finishLow,omitzero"`
	FinishHigh time.Time `json:"finishHigh,omitzero"`
}

// doneAt is when a verified or merged task was done: when a hand-in on its
// locked spec first passed the checker, or the zero time if none did, as
// for a task someone marked done by hand. One that was turned down or
// reverted counts only if nothing else passed and the task is merged all
// the same.
func doneAt(ts TaskStatus, hs []dataapi.Doc, verdicts map[string]verdict) time.Time {
	if ts.State != StateVerified && ts.State != StateMerged {
		return time.Time{}
	}
	var at, rejected time.Time
	for _, h := range hs {
		v, first := verdicts[lastSegment(h.Path)], &at
		if v.rejected != nil {
			first = &rejected
		}
		if v.outcome == "pass" && str(h.Data, "specHash") == ts.SpecHash && (first.IsZero() || v.at.Before(*first)) {
			*first = v.at
		}
	}
	if ts.State == StateMerged {
		return cmp.Or(at, rejected)
	}
	return at
}

// forecast works out a problem's forecast from its tasks at now. Each
// range needs MinForecast done tasks that say what it needs: their tokens,
// or when they were done.
func forecast(tasks []TaskStatus, now time.Time) Forecast {
	var f Forecast
	var tokens []int64
	for _, t := range tasks {
		if len(t.Parts) > 0 { // which count for themselves
			continue
		}
		switch t.State {
		case StateVerified, StateMerged:
			f.Done++
			if t.Tokens > 0 {
				tokens = append(tokens, t.Tokens)
			}
		case StateClosed:
		default:
			f.Left++
		}
	}
	if f.Done < MinForecast {
		f.Need = MinForecast - f.Done
	}
	if f.Left == 0 {
		return f
	}
	if len(tokens) >= MinForecast {
		low, high := quartiles(tokens)
		f.TokensLow, f.TokensHigh = int64(f.Left)*low, int64(f.Left)*high
	}
	if low, high, ok := asLately(tasks, now); ok {
		f.FinishLow, f.FinishHigh = now.Add(low), now.Add(high)
	} else if one, n := pace(tasks, now); n >= MinForecast {
		rest, off := float64(f.Left)*float64(one), 1/math.Sqrt(float64(n))
		f.FinishLow, f.FinishHigh = now.Add(time.Duration(rest/(1+off))), now.Add(time.Duration(rest/(1-off)))
	}
	return f
}

// lately is how many of the tasks that were done last a forecast goes by, where it
// can: more agents, a faster checker or another rule soon make the ones before
// them say little.
const lately = 7

// asLately is how long the tasks left take if they go like the last ones: by what one
// took from when somebody took up its tests until it was done, and by how many
// were worked on side by side. One that is under way needs what is left of that, or a
// little more if it is late. The desk has to know of MinForecast of the last ones when
// somebody took up their tests, which it does if they were written through it.
func asLately(tasks []TaskStatus, now time.Time) (low, high time.Duration, ok bool) {
	var done, left []TaskStatus
	for _, t := range tasks {
		switch {
		case t.State == StateClosed || len(t.Parts) > 0:
		case t.State != StateVerified && t.State != StateMerged:
			left = append(left, t)
		case !t.DoneAt.IsZero():
			done = append(done, t)
		}
	}
	slices.SortFunc(done, func(x, y TaskStatus) int { return x.DoneAt.Compare(y.DoneAt) })
	var (
		took  []time.Duration
		spans []span
		work  time.Duration
	)
	for _, t := range done[max(0, len(done)-lately):] {
		if from := t.takenUp(); !from.IsZero() && t.DoneAt.After(from) {
			took, spans, work = append(took, t.DoneAt.Sub(from)), append(spans, span{from, t.DoneAt}), work+t.DoneAt.Sub(from)
		}
	}
	if len(took) < MinForecast {
		return 0, 0, false
	}
	sideBySide := float64(work) / float64(together(spans))
	one, slow := quartiles(took)
	var longest, all [2]time.Duration
	for _, t := range left {
		var had time.Duration
		if from := t.takenUp(); !from.IsZero() {
			had = now.Sub(from)
		}
		for i, needs := range [2]time.Duration{max(one-had, one/10), max(slow-had, had/4)} {
			longest[i], all[i] = max(longest[i], needs), all[i]+needs
		}
	}
	for i := range longest {
		longest[i] = max(longest[i], time.Duration(float64(all[i])/sideBySide))
	}
	return longest[0], longest[1], true
}

// takenUp is when somebody first took up the task's tests, or the zero time if nobody
// has, as far as the desk knows: they may have been written somewhere else.
func (ts TaskStatus) takenUp() time.Time {
	var at time.Time
	if ts.Writing != nil {
		at = ts.Writing.Since
	}
	for _, w := range ts.Writes {
		if from := cmp.Or(w.Started, w.Ended); at.IsZero() || !from.IsZero() && from.Before(at) {
			at = from
		}
	}
	return at
}

// span is a time in which a task was there to do, or was worked on.
type span struct{ from, to time.Time }

// together is how long at least one of the spans went on.
func together(spans []span) time.Duration {
	slices.SortFunc(spans, func(x, y span) int { return x.from.Compare(y.from) })
	var (
		d    time.Duration
		upTo time.Time
	)
	for _, s := range spans {
		if s.from.Before(upTo) {
			s.from = upTo
		}
		if s.to.After(s.from) {
			d += s.to.Sub(s.from)
			upTo = s.to
		}
	}
	return d
}

// pace is what one of a problem's tasks took so far: the time in which the
// problem had one to do, by the n that got done in it. Tasks are worked on side
// by side, so several can be done within minutes after a day of work. That day
// counts, as does the time since, unless there was nothing to do. A task that
// somebody marked done by hand or closed says nothing about it.
func pace(tasks []TaskStatus, now time.Time) (one time.Duration, n int) {
	var spans []span
	for _, t := range tasks {
		done := t.State == StateVerified || t.State == StateMerged
		if t.State == StateClosed || len(t.Parts) > 0 || done && t.DoneAt.IsZero() {
			continue
		}
		to := now
		if done {
			to = t.DoneAt
			n++
		}
		spans = append(spans, span{t.created, to})
	}
	return together(spans) / time.Duration(max(n, 1)), n
}

// quartiles are the lower and upper quartile of xs, rounded outward to
// values it has, so a few values give a wide range rather than a made-up
// narrow one.
func quartiles[T cmp.Ordered](xs []T) (low, high T) {
	s := slices.Clone(xs)
	slices.Sort(s)
	n := len(s) - 1
	return s[n/4], s[(3*n+3)/4]
}

// areaOf is the area a spec's file names, if it parses.
func areaOf(spec dataapi.Doc) string {
	l, err := problems.Parse(SpecFile, []byte(str(spec.Data, "body")))
	if err != nil {
		return ""
	}
	return l.Spec.Area
}

// seatOf is the seat kind of a lease's holder: a house agent holds as
// itself, by its own name; a person's agent holds as its person.
func seatOf(holder, agent string) string {
	switch {
	case strings.HasPrefix(holder, "agent:"):
		return SeatHouse
	case agent != "":
		return SeatOwn
	}
	return SeatPerson
}

// made says whether c made a hand-in: they are its author, or the house
// agent that made it, which a hand-in names with no author.
func (c Caller) made(h dataapi.Doc) bool {
	if author := str(h.Data, "author"); author != "" {
		return c.Person == author
	}
	return c.Person == "" && c.Agent != "" && c.Agent == str(h.Data, "agent")
}

// madeBy is who made a hand-in, as a lease names its holder, and with which
// agent.
func madeBy(h dataapi.Doc) (holder, agent string) {
	holder, agent = str(h.Data, "author"), str(h.Data, "agent")
	if holder == "" {
		holder = "agent:" + agent
	}
	return holder, agent
}

// draftedBy is who drafted a spec, and with which agent. A house agent's
// names no writer.
func draftedBy(spec dataapi.Doc) (writer, agent string) {
	writer, agent = str(spec.Data, "writer"), str(spec.Data, "agent")
	if writer == "" {
		writer = "agent:" + agent
	}
	return writer, agent
}

// attempts are a task's ended leases, oldest first, each with the hand-in
// it ended with: the desk names a hand-in after its lease, task-nanos, as
// it does the release that ends it. A hand-in with no release, whose lease
// didn't end or that someone made without the desk, is an attempt of its
// own, which shows only with its hand-in.
func attempts(rs []Release, hs []dataapi.Doc, verdicts map[string]verdict, c Caller) []Attempt {
	byID := map[string]dataapi.Doc{}
	for _, h := range hs {
		byID[lastSegment(h.Path)] = h
	}
	var out []Attempt
	for _, r := range rs {
		a := Attempt{Holder: r.Holder, Agent: r.Agent, Model: r.Model, Seat: seatOf(r.Holder, r.Agent), SpecHash: r.SpecHash,
			Started: r.StartedAt, Ended: r.At, Outcome: r.Reason, Why: r.Why, Note: r.Note, Question: r.Question, Upheld: r.Upheld, Tokens: r.Tokens}
		if h, ok := byID[r.id]; ok {
			delete(byID, r.id)
			a.handIn(r.id, h, verdicts[r.id], c)
		}
		out = append(out, a)
	}
	for id, h := range byID {
		holder, agent := madeBy(h)
		a := Attempt{Holder: holder, Agent: agent, Seat: seatOf(holder, agent), SpecHash: str(h.Data, "specHash"),
			Started: claimedAt(id), Ended: timeOf(h.Data, "createdAt"), Outcome: ReasonDone}
		if a.handIn(id, h, verdicts[id], c) {
			out = append(out, a)
		}
	}
	// An attempt whose start nobody knows goes by when it ended.
	slices.SortFunc(out, func(x, y Attempt) int {
		return cmp.Or(cmp.Or(x.Started, x.Ended).Compare(cmp.Or(y.Started, y.Ended)), x.Ended.Compare(y.Ended),
			strings.Compare(x.Handin, y.Handin))
	})
	return out
}

// handIn adds a hand-in to its attempt if c may see it: once the checker
// verified it, or if c made it. It says whether it did.
func (a *Attempt) handIn(id string, h dataapi.Doc, v verdict, c Caller) bool {
	verified, _ := h.Data["verified"].(bool)
	verified = verified || v.outcome == "pass"
	if !verified && !c.made(h) {
		return false
	}
	a.Handin, a.Patch, a.Verdict, a.Verified, a.Failed = id, str(h.Data, "patch"), v.outcome, verified, v.failed
	a.Rejected = v.rejected
	return true
}

// judged is where a task's hand-ins on its locked spec leave it: verified
// once the checker passed one, checking while one waits for its verdict,
// and nowhere otherwise. One on a spec that a newer lock replaced doesn't
// count, and neither does one that was turned down or reverted since.
func judged(specHash string, hs []dataapi.Doc, verdicts map[string]verdict) string {
	state := ""
	for _, h := range hs {
		v := verdicts[lastSegment(h.Path)]
		if str(h.Data, "specHash") != specHash || v.rejected != nil {
			continue
		}
		if verified, _ := h.Data["verified"].(bool); verified || v.outcome == "pass" {
			return StateVerified
		}
		if v.outcome == "" {
			state = StateChecking
		}
	}
	return state
}

// startsFrom is the last of a task's hand-ins on its locked spec that passed
// and don't count any more, if that one only stopped fitting in, or "".
func startsFrom(specHash string, hs []dataapi.Doc, verdicts map[string]verdict) string {
	var id string
	var last *Rejected
	for _, h := range hs {
		r := verdicts[lastSegment(h.Path)].rejected
		if r != nil && str(h.Data, "specHash") == specHash && (last == nil || r.At.After(last.At)) {
			id, last = lastSegment(h.Path), r
		}
	}
	if !last.Unfit() {
		return ""
	}
	return id
}

// state is where the task stands on the map.
func (ts TaskStatus) state(hs []dataapi.Doc, verdicts map[string]verdict) string {
	switch ts.Status {
	case "closed":
		return StateClosed
	case "done":
		return StateMerged
	}
	if ts.SpecHash == "" {
		return StateNoLock
	}
	if s := judged(ts.SpecHash, hs, verdicts); s != "" {
		return s
	}
	if ts.Holder != nil {
		return StateLeased
	}
	return StateOpen
}

// attention is why a task that is open or waits for a lock needs somebody at
// now, after these tries of those who made its change. A newer spec on its way
// to a lock fixes whatever its locked spec needs, so then the task needs only
// what that spec waits for: an attack or the lock, and nobody while the checker
// writes its card.
func (b *board) attention(ts TaskStatus, tries []Release, p problem, now time.Time) []Attention {
	newest, drafted := b.newest[ts.Task]
	if ts.SpecHash == "" {
		if !drafted {
			return []Attention{{Reason: NeedsSpec, Detail: "Nobody has drafted a spec for it yet.",
				Fix: "Draft its spec: tests that fail on the base and pass once the task is done.", since: ts.created}}
		}
		return b.toLock(newest, p, now)
	}
	var out []Attention
	n, last := 0, time.Time{}
	for _, r := range tries {
		if r.SpecHash != ts.SpecHash {
			continue
		}
		n, last = n+1, latest(last, r.logged)
		if r.callsWrong() {
			detail := "An attempt gave it back saying its spec seems wrong" + r.note()
			out = append(out, Attention{Reason: NeedsSpecFix, Detail: detail, since: r.logged,
				Fix: "Read its note, then draft and lock a fixed spec. The desk doesn't hand the task out until then. If the tests are right all the same, whoever gave it back takes that back, or an owner of the problem says so: flyerbase desk uphold -task " + ts.Task + " -why REASON"})
		}
	}
	if ts.Spec == "" {
		return b.untestedNeeds(ts, tries, p, out, n, last, now)
	}
	if a := b.notMeant[ts.SpecHash]; a != nil {
		out = append(out, a.needsNewTests())
	}
	if len(out) == 0 && n < p.maxAttempts {
		out = b.givenBack(ts, tries, now)
	}
	if n >= p.maxAttempts {
		had := fmt.Sprintf("%d attempts", n)
		if n == 1 {
			had = "1 attempt"
		}
		out = append(out, Attention{Reason: NeedsOverAttempts, since: last,
			Detail: fmt.Sprintf("Its locked spec has had %s, and the problem allows %d.", had, p.maxAttempts),
			Fix:    "Read the attempts' notes, then split the task or lock a fixed spec, or raise the problem's maxAttempts."})
	}
	if len(out) > 0 && len(b.locked[lastSegment(newest.Path)]) == 0 {
		fix := b.toLock(newest, p, now)
		if len(fix) == 0 || fix[0].Reason != NeedsSpec {
			return fix
		}
		out = append(out, fix...) // that one won't do either
	}
	return out
}

// note ends a sentence about the release with what its holder said, if
// anything.
func (r Release) note() string {
	if r.Note == "" {
		return "."
	}
	return ": " + r.Note
}

// givenBack is what an open task needs from a person, when the desk keeps it
// from whoever gave it back. Anyone else still gets it, but that person's
// other agents don't, and often there is nobody else.
func (b *board) givenBack(ts TaskStatus, tries []Release, now time.Time) []Attention {
	for _, r := range slices.Backward(tries) {
		if r.SpecHash != ts.SpecHash || !r.withheld(b.tree, now) {
			continue
		}
		if r.Why == WhyTooBig {
			return []Attention{{Reason: NeedsSplit, Detail: "An attempt gave it back as too big" + r.note(),
				Fix: "Split it into smaller tasks, or lock a spec that asks for less. Until then, the desk keeps it from whoever gave it back."}}
		}
		if !b.othersLeft(ts.Task) { // while one is left, a merge brings this one back
			return []Attention{{Reason: NeedsOtherTask, Detail: "An attempt gave it back because it needs another task first, and no other is left to merge" + r.note(),
				Fix: "Add the task it needs, or lock a spec that does without it."}}
		}
	}
	return nil
}

// othersLeft says that a task other than this one is still to merge, and can without
// it: one that comes after it can't, and neither can an item that is made in parts.
func (b *board) othersLeft(task string) bool {
	for id, t := range b.tasks {
		if id != task && str(t.Data, "status") == "open" && !b.inParts(id) && !b.comesAfter(id, task) {
			return true
		}
	}
	return false
}

// lockAttacks is how many attacks a task's tests had had when its problem's
// rules made a lock, or 0 for one that a person made.
func lockAttacks(lock map[string]any) int {
	n, _ := lock["attacks"].(float64)
	return int(n)
}

// gap is what a spec's tests were known to let through when a lock was made,
// or nil if the lock accepts no fakes. Two agents that agree on more tests weigh
// none of those, so what the lock before accepted stays: the fakes were often
// written on top of the same first change, and an added test that catches one may do
// so for a mistake that they all have, and not for what got it past the others.
func (b *board) gap(lock dataapi.Doc) *Gap {
	g := b.accepts(lock)
	if str(lock.Data, "opinion") == "" {
		return g
	}
	under, _ := foundation(b.locks, str(lock.Data, "task"))
	before := b.accepts(under)
	if before == nil {
		return g
	}
	var still []PassingFake
	if g != nil {
		still = g.Fakes
	}
	in := func(fs []PassingFake) func(PassingFake) bool {
		return func(f PassingFake) bool {
			return slices.ContainsFunc(fs, func(o PassingFake) bool { return o.Patch == f.Patch })
		}
	}
	caught := len(slices.DeleteFunc(slices.Clone(before.Fakes), in(still)))
	// And what was only tried since.
	before.Fakes = append(before.Fakes, slices.DeleteFunc(slices.Clone(still), in(before.Fakes))...)
	if caught > 0 {
		before.Why = strings.TrimSpace(fmt.Sprintf("%s Tests that were added since catch %d of them, maybe for another mistake that they make too.", before.Why, caught))
	}
	return before
}

// accepts is what whoever made a lock, a person or the problem's rules, knew to get
// past its tests and accepted.
func (b *board) accepts(lock dataapi.Doc) *Gap {
	accepted := strs(lock.Data, "accepted")
	if len(accepted) == 0 {
		return nil
	}
	g := &Gap{By: str(lock.Data, "by"), Why: str(lock.Data, "why"), Card: str(lock.Data, "card")}
	if c, ok := b.cardNamed(g.Card); ok {
		g.Fakes = c.passing()
	}
	if len(g.Fakes) == 0 {
		for _, p := range accepted {
			g.Fakes = append(g.Fakes, PassingFake{Patch: p})
		}
	}
	return g
}

// passing is the hand-in that a task is done with: the one that passed on its
// locked spec and still counts, the first of them if several do. It is nil
// where none does, as for a task that someone marked done by hand.
func passing(specHash string, hs []dataapi.Doc, verdicts map[string]verdict) (*dataapi.Doc, verdict) {
	var first *dataapi.Doc
	var of verdict
	for _, h := range hs {
		v := verdicts[lastSegment(h.Path)]
		if str(h.Data, "specHash") != specHash || v.rejected != nil {
			continue
		}
		if verified, _ := h.Data["verified"].(bool); !verified && v.outcome != "pass" {
			continue
		}
		if first == nil || v.at.Before(of.at) {
			first, of = &h, v
		}
	}
	return first, of
}

// toMerge is what a verified task needs: a merge of the pull request that
// passed, once a review has looked at what the checker names in it and for
// what the tests are known to let through. A person who finds that it only
// suits the tests turns it down. What an agent has against it comes first, above
// all if the change fails a test that shows it.
func toMerge(ts TaskStatus, problemID string) []Attention {
	pull, passed := str(ts.passing.Data, "patch"), ts.verdict
	a := Attention{Reason: NeedsMerge, Detail: "Its pull request passed every check, and hasn't been merged yet.", Fix: "Review and merge " + pull, Pull: pull}
	a.ReadFirst, a.Coverage = passed.toReview(pull)
	if a.Coverage != nil {
		a.Detail = strings.TrimSpace(a.Detail + " " + a.Coverage.String())
	}
	if g := ts.Gap; g != nil {
		var names []string
		for _, f := range g.Fakes {
			names = append(names, cmp.Or(f.Name, short(f.Patch)))
		}
		a.Detail += fmt.Sprintf(" But its tests are known to let wrong fixes through (%s). ", strings.Join(names, ", "))
		if g.By != "" {
			a.Detail += "Whoever locked them accepted that: "
		}
		a.Detail += g.Why
		a.Fix = fmt.Sprintf("Check that %s is no fix like those, which flyerbase desk card -card %s shows, then merge it", pull, g.Card)
	}
	if rs := ts.read(); len(rs) > 0 && rs[0].Objects {
		r, or := rs[0], strings.ToLower(a.Fix[:1])+a.Fix[1:]
		if r.shown() {
			a.Detail += " An agent that read it objects, and it fails the tests that the agent brought: " + clip(r.Says)
			if o := r.Test.Opinion; o != nil && o.Agrees {
				a.Detail += " Another agent agrees with those tests: " + clip(o.Says)
			} else if o != nil {
				a.Detail += " Another agent doesn't agree with those tests: " + clip(o.Says)
			}
			a.Fix = fmt.Sprintf("Look first at those tests, which flyerbase desk card -card %s shows. If the task asks for what they check, lock them, which turns the change down. If it doesn't, %s", r.Test.Card, or)
		} else {
			a.Detail += " An agent that read it objects: " + clip(r.Says)
			a.Fix = "Find out first whether that agent is right. If it isn't, " + or
		}
	}
	switch n := len(a.ReadFirst); n {
	case 0:
	case 1:
		a.Fix += ". Start with the place in it that the checker names"
	default:
		a.Fix += fmt.Sprintf(". Start with the %d places in it that the checker names", n)
	}
	a.Fix += fmt.Sprintf(". If it only suits the tests, turn it down: flyerbase desk reject -problem %s -task %s -why REASON", problemID, ts.Task)
	return []Attention{a}
}

// toReview is where a reviewer of pull starts, and how much of its new code
// the tests run, as the verdict on it says. One from before the checker looked
// says neither.
func (v verdict) toReview(pull string) ([]Place, *problems.Coverage) {
	var body struct {
		ReadFirst []problems.Place   `json:"readFirst"`
		Coverage  *problems.Coverage `json:"coverage"`
	}
	if json.Unmarshal([]byte(v.body), &body) != nil {
		return nil, nil
	}
	var out []Place
	for _, p := range body.ReadFirst {
		out = append(out, Place{Place: p, Link: inDiff(pull, p)})
	}
	return out, body.Coverage
}

// lucky names the tests that a hand-in that passed had failed first, and passed when all of
// them ran once more. They aren't its task's.
func (v verdict) lucky() []string {
	var body struct {
		Passed bool                  `json:"passed"`
		Others []problems.TestResult `json:"others"`
	}
	if json.Unmarshal([]byte(v.body), &body) != nil || !body.Passed {
		return nil
	}
	var out []string
	for _, t := range body.Others {
		out = append(out, t.Package+" "+t.Test)
	}
	return out
}

var gitHubPull = regexp.MustCompile(`^https://github\.com/[^/?#]+/[^/?#]+/pull/[0-9]+$`)

// inDiff is where GitHub shows a place in pull's diff, or "" for a pull
// request that isn't on github.com. GitHub names a file in a diff by the
// hash of its path, and a line of its new version by R and its number.
func inDiff(pull string, p problems.Place) string {
	if !gitHubPull.MatchString(pull) {
		return ""
	}
	link := fmt.Sprintf("%s/files#diff-%x", pull, sha256.Sum256([]byte(p.Path)))
	if p.Code == "" { // the whole file, which need not have lines
		return link
	}
	return fmt.Sprintf("%sR%d", link, p.Line)
}

// toLock is what a spec nobody has locked needs from a person at now: an
// attack, if no agent makes one by itself; a lock, if the card on it says it
// can be locked; or a new spec, if the card says it can't. While an agent
// attacks it or comes to it next, or the checker writes a card with everything on
// it, it needs nobody. Nor does it where the problem's rules lock it, or where
// nobody attacks it any more.
func (b *board) toLock(spec dataapi.Doc, p problem, now time.Time) []Attention {
	id := lastSegment(spec.Path)
	if b.lockAfter > 0 {
		if r := b.ruling(spec); r.say != "" {
			return b.byRules(spec, r, p, now)
		}
	}
	cs := b.cards[id]
	switch {
	case len(cs) == 0 && b.unattacked(spec):
		if now.Sub(bornAt(spec)) < AttackWithin || b.attackComes(spec, p) {
			return nil
		}
		fix, tell := b.whoAttacks(spec)
		return []Attention{{Reason: NeedsAttack, Fix: fix, Tell: tell, since: bornAt(spec), spec: id,
			Detail: fmt.Sprintf("No agent has tried to cheat the tests of its newest spec, %s, yet. The checker writes the card that a lock needs once one has.", id)}}
	case len(cs) == 0 || b.misses(cs[0]) != "":
		return nil
	case !cs[0].lockable:
		fix := "Draft a new spec that fixes what the card found."
		if len(cs[0].acceptable) > 0 {
			fix = "Draft a new spec whose tests catch the fakes that passed every gate. A locker who knows that a review would catch them can accept them and lock this one."
		}
		return []Attention{{Reason: NeedsSpec, Detail: fmt.Sprintf("The card on its newest spec, %s, blocks locking: %s", id, firstBlocking(cs[0].body)), Fix: fix, since: cs[0].at}}
	}
	return []Attention{{Reason: NeedsLock, Detail: fmt.Sprintf("Its spec %s is ready to lock, at %s risk.", id, cs[0].risk),
		Fix: "Lock it in the lock queue: on the Tests to lock page, or with flyerbase desk locks."}}
}

// byRules is what a spec needs at now once the problem's rules have looked at
// its card: nobody, if they lock it; another attack; or a new version from
// its writer.
func (b *board) byRules(spec dataapi.Doc, r ruling, p problem, now time.Time) []Attention {
	id, c := lastSegment(spec.Path), r.card
	switch {
	case r.say == RulesLock:
		return nil
	case len(r.extra) > 0:
		return []Attention{{Reason: NeedsSpec, since: c.at, Detail: fmt.Sprintf("The problem's rules lock test files and what is in a testdata directory, and nothing else. Its newest spec, %s, also brings %s.", id, clip(strings.Join(r.extra, ", "))),
			Fix: "Publish a version with what the tests need in a test file or under testdata/, or have a locker who has read it all lock this one."}}
	case r.say == RulesAttack:
		if now.Sub(c.at) < AttackWithin || b.attackComes(spec, p) {
			return nil
		}
		why := fmt.Sprintf("The attack on its newest spec, %s, doesn't count for the problem's rules: %s.", id, b.lacks(c))
		if b.follows(spec) {
			why = fmt.Sprintf("Nobody was to attack its newest spec, %s, since it follows the last attack on its tests. But %s.", id, b.untold(c))
		}
		fix, tell := b.whoAttacks(spec)
		return []Attention{{Reason: NeedsAttack, Fix: fix, Tell: tell, since: c.at, spec: id, Detail: why}}
	case c.lockable:
		return []Attention{{Reason: NeedsSpec, since: c.at, Detail: fmt.Sprintf("The problem's rules can't lock its newest spec, %s: its writer's model, %s, names no family that they know, so nothing shows that an attack comes from another.", id, str(spec.Data, "model")),
			Fix: "Publish it again from an agent whose revision names its model, or have a locker lock it."}}
	case len(c.acceptable) == 0:
		return []Attention{{Reason: NeedsSpec, since: c.at, Detail: fmt.Sprintf("The card on its newest spec, %s, blocks locking: %s", id, firstBlocking(c.body)),
			Fix: "Draft a new spec that fixes what the card found."}}
	}
	var names []string
	for _, f := range c.passing() {
		names = append(names, f.Name)
	}
	fakes, them := "1 wrong fix gets", "it"
	if len(names) != 1 {
		fakes, them = fmt.Sprintf("%d wrong fixes get", len(names)), "them"
	}
	had := fmt.Sprintf("It has had %d of the %d attacks after which the problem's rules lock whatever still gets past.", r.round, b.lockAfter)
	switch {
	case b.closeGaps && r.round < b.lockAfter:
		had = fmt.Sprintf("It has had %d of the %d attacks after which the problem's rules lock the version that follows.", r.round, b.lockAfter)
	case b.closeGaps:
		had = "That was the last attack: the problem's rules lock the version that follows, and nobody attacks it."
	}
	return []Attention{{Reason: NeedsSpec, since: c.at,
		Detail: fmt.Sprintf("%s past the tests of its newest spec, %s: %s. %s", fakes, id, strings.Join(names, ", "), had),
		Fix:    fmt.Sprintf("Publish a version whose tests catch %s. The patches: flyerbase desk card -card %s -fakes DIR", them, c.id)}}
}

// attackComes says that an agent which may attack a spec is at work on the problem: it is
// on this one, or gets it from the desk next, or once it is through with those that waited
// longer.
func (b *board) attackComes(spec dataapi.Doc, p problem) bool {
	task := b.tasks[str(spec.Data, "task")]
	return slices.ContainsFunc(b.next, func(a Assistant) bool {
		return p.notIndependent(a, spec.Data, task.Data) == "" && b.barred(a, lastSegment(spec.Path)) == ""
	})
}

// whoAttacks says how to get an attack on a spec: from whose agent, on which
// model, as far as the spec says who wrote it, and what to tell that agent. A
// screen may show it once for several tasks, so it doesn't speak of one spec.
func (b *board) whoAttacks(spec dataapi.Doc) (fix, tell string) {
	who, model := "Have one of your agents attack the tests", ""
	writer, family := str(spec.Data, "writer"), problems.ModelFamily(str(spec.Data, "model"))
	if writer != "" && (!(problem{owner: b.owner, owners: b.owners}).owns(writer) || family == "" && str(spec.Data, "model") != "") {
		who = "Have someone other than the writer send an agent to attack the tests"
	}
	if family != "" {
		model = ", on a model that isn't from " + problems.FamilyName(family)
	}
	problem := str(spec.Data, "problem")
	if b.joinURL == "" {
		return fmt.Sprintf("%s%s: flyerbase desk review -problem %s hands out one spec at a time, as desk_review_next does.", who, model, problem), ""
	}
	tell = b.tellAgent(problem)
	return fmt.Sprintf("%s%s. Tell it: %s", who, model, tell), tell
}

// tellAgent is all that a person has to tell an agent of theirs, whatever the
// problem needs: the desk gives it work that it may do.
func (b *board) tellAgent(problem string) string {
	return fmt.Sprintf("Read %s and work on problem %s.", b.joinURL, problem)
}
