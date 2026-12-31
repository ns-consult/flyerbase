// Package desk hands out a shared problem's tasks to the people and agents
// who work it, holds their leases while they heartbeat, and records why
// each lease ends. People's own agents, sponsored seats and house agents
// use the same desk (ADR-0017). The rules in examples/problems decide every
// write: the desk writes leases, releases and holder counts as itself and
// nothing else, so a lease can't outlive its heartbeats and nobody holds
// more than the problem allows. See docs/problems.md, "The desk".
package desk

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/problems"
	"github.com/ns-consult/flyerbase/internal/query"
)

// DefaultLease is how long a lease lasts past its last heartbeat, and
// DefaultMaxHold how long anyone may hold one task, heartbeats or not.
const (
	DefaultLease   = 5 * time.Minute
	DefaultMaxHold = 2 * time.Hour
)

// Reasons a lease ends, as the releases collection records them.
const (
	ReasonDone    = "done"
	ReasonGaveUp  = "gave-up"
	ReasonExpired = "expired"
	ReasonRevoked = "revoked" // the desk took it back: the task was closed, or needs no more tests
)

// Why a holder gives a task back. They are the swarm's release reasons, so
// nobody is pushed to fake a result to get out of a task. What the desk does
// with the task then is Release.withheld's to say.
const (
	WhySpecSeemsWrong = "spec_seems_wrong"
	WhyNeedsOtherTask = "needs_other_task"
	WhyTooBig         = "too_big"
	WhyOutOfTime      = "out_of_time"
	WhyOther          = "other"
)

// Whys are the reasons Release takes from someone who makes a task's change.
// Whoever writes its tests gives one of WriterWhys.
var Whys = []string{WhySpecSeemsWrong, WhyNeedsOtherTask, WhyTooBig, WhyOutOfTime, WhyOther}

// WhyStopped is why a program gives a task back for the agent that it started: its
// person stopped it, or it couldn't work, as when a plan is used up for now. That says
// nothing about the task, so it is no attempt at it (tries). Release takes it for a
// change and for tests, and agents aren't told of it.
const WhyStopped = "stopped"

// maxNote bounds the notes on heartbeats and releases, as the contracts do.
const maxNote = 200

var (
	// ErrNotAllowed means the caller is not the problem's owner, a member
	// or one of its house agents.
	ErrNotAllowed = errors.New("not allowed")
	// ErrNoTask means no task is ready for the caller: every open task is
	// unlocked, held, handed in, disputed, out of attempts or kept from the
	// caller, who gave it back or wrote its tests.
	ErrNoTask = errors.New("no task is ready")
	// ErrNotHolder means the caller doesn't hold the task's lease.
	ErrNotHolder = errors.New("not the holder")
	// ErrLapsed means the lease ran out.
	ErrLapsed = errors.New("the lease has lapsed")
	// ErrBusy means that the caller holds a task that they took to do something
	// else with than what they ask for now.
	ErrBusy = errors.New("finish what you hold first")
	// ErrAtLimit means the caller holds as many leases as the problem allows.
	ErrAtLimit = errors.New("at the lease limit")
	// ErrOverBudget means the work on the problem has spent its token budget, or an
	// agent what its person lets it take (Desk.allows), so the desk hands out nothing
	// new until its owner, or that person, raises it.
	ErrOverBudget = errors.New("over budget")
)

// Caller is who asks the desk for work, as its endpoint verified them.
type Caller struct {
	// Person is the person the work is for: a signed-in person, or the one
	// an agent acts for. Empty for a house agent, which works as itself.
	Person string
	// Agent is the agent making the call, if an agent makes it.
	Agent string
	// Model is the agent's revision as its token names it, such as the
	// model it runs. Its leases and their releases keep it.
	Model string
}

// holder is who a lease counts against: the person, or a house agent by
// its own name.
func (c Caller) holder() string {
	if c.Person != "" {
		return c.Person
	}
	return "agent:" + c.Agent
}

func (c Caller) String() string {
	switch {
	case c.Person != "" && c.Agent != "":
		return c.Agent + " for " + c.Person
	case c.Person != "":
		return c.Person
	}
	return "house agent " + c.Agent
}

// Desk hands out one env's problems.
type Desk struct {
	// Data is the Data API with the desk's own credentials (a workload
	// with the desk role).
	Data Client
	// Lease and MaxHold default to DefaultLease and DefaultMaxHold.
	Lease, MaxHold time.Duration
	// Now is the clock leases are measured by; nil means time.Now.
	Now func() time.Time
	// Moved, if set, is told a problem's id each time the desk did something
	// that can move the problem's tasks, so that its live feed follows. It
	// must not block: a Tracker's Moved doesn't.
	Moved func(problemID string)
	// JoinURL is where agents read the desk's join.txt, for advice that says
	// what to tell one; empty when the desk serves none.
	JoinURL string
	// Push is what sends people's alerts at the moment, and PagesURL the address
	// under which its pages are, without a slash at the end. A desk without either
	// a Push or what it gives sends none.
	Push     func() AlertSender
	PagesURL string

	authors sync.Map   // spec id -> []author, of the specs that authorsOf has read
	used    usedLately // what people's agents took, for their limits
	giving  sync.Mutex // held while an agent is given something that no other may have (gives)
}

func (d *Desk) now() time.Time {
	if d.Now != nil {
		return d.Now().UTC()
	}
	return time.Now().UTC()
}

// moved says that a problem's tasks may have moved.
func (d *Desk) moved(problemID string) {
	if d.Moved != nil {
		d.Moved(problemID)
	}
}

func (d *Desk) lease() time.Duration   { return cmp.Or(d.Lease, DefaultLease) }
func (d *Desk) maxHold() time.Duration { return cmp.Or(d.MaxHold, DefaultMaxHold) }

// Lease is a task someone is working on now.
type Lease struct {
	Problem string `json:"problem"`
	Task    string `json:"task"`
	Holder  string `json:"holder"`
	Agent   string `json:"agent,omitempty"`
	// For is ForTests where the holder writes the task's tests, and empty
	// where they make its change.
	For string `json:"for,omitempty"`
	// SpecHash is the locked spec that the change has to pass.
	SpecHash string `json:"specHash,omitempty"`
	// ClaimedAt is when the lease began, ExpiresAt when it lapses without
	// another heartbeat, and HoldEndsAt when it lapses whatever happens.
	ClaimedAt  time.Time `json:"claimedAt"`
	ExpiresAt  time.Time `json:"expiresAt"`
	HoldEndsAt time.Time `json:"holdEndsAt"`
	// Note is what the holder said it was doing at its last heartbeat.
	Note string `json:"note,omitempty"`
	// Model is the agent's revision, when an agent holds the lease.
	Model string `json:"model,omitempty"`
	// Tokens is the most tokens the holder has said the attempt spent so
	// far, at a heartbeat.
	Tokens int64 `json:"tokens,omitempty"`

	version uint64
	beatAt  time.Time // when its holder last sent a heartbeat
	logged  time.Time // when the log recorded the claim, and ClaimedAt by the desk's clock
}

// MaxAttemptTokens bounds the tokens an attempt says it spent, so a count
// that went wrong can't swamp a problem's total.
const MaxAttemptTokens = 1_000_000_000

// checkTokens checks a count of tokens an attempt says it spent.
func checkTokens(n int64) error {
	if n < 0 || n > MaxAttemptTokens {
		return fmt.Errorf("tokens %d: want 0 to %d, what this attempt has spent so far by your own count", n, MaxAttemptTokens)
	}
	return nil
}

// tokensOf is a count of tokens a document holds, or 0.
func tokensOf(m map[string]any, k string) int64 {
	if n, ok := m[k].(float64); ok && n >= 1 && n <= MaxAttemptTokens {
		return int64(n)
	}
	return 0
}

func (d *Desk) leaseOf(doc dataapi.Doc) Lease {
	m := doc.Data
	l := Lease{Problem: str(m, "problem"), Task: str(m, "task"), Holder: str(m, "holder"), Agent: str(m, "agent"),
		For: str(m, "for"), SpecHash: str(m, "specHash"), ClaimedAt: timeOf(m, "createdAt"), ExpiresAt: timeOf(m, "expiresAt"),
		Note: str(m, "note"), Model: str(m, "model"), Tokens: tokensOf(m, "tokens"), version: doc.Version, beatAt: timeOf(m, "heartbeatAt"),
		logged: bornAt(doc)}
	l.HoldEndsAt = l.ClaimedAt.Add(d.maxHold())
	return l
}

func (l Lease) heldBy(c Caller) bool { return l.Holder == c.holder() && l.Agent == c.Agent }

// attemptID is the document id of the lease's release and hand-in:
// task-nanos, from when the lease began.
func (l Lease) attemptID() string {
	return l.Task + "-" + strconv.FormatInt(l.ClaimedAt.UnixNano(), 10)
}

// lapsed says whether a lease has run out at now, and why.
func (l Lease) lapsed(now time.Time, lease time.Duration) (bool, string) {
	switch {
	case !now.Before(l.HoldEndsAt):
		return true, "held for the maximum of " + l.HoldEndsAt.Sub(l.ClaimedAt).String()
	case !now.Before(l.ExpiresAt):
		return true, "no heartbeat within " + lease.String()
	}
	return false, ""
}

// Release is how a lease ended: one attempt at a task, or at its tests.
type Release struct {
	Task   string `json:"task"`
	Holder string `json:"holder"`
	Agent  string `json:"agent,omitempty"`
	Model  string `json:"model,omitempty"`
	// For is what the lease was for, as on the lease.
	For      string `json:"for,omitempty"`
	SpecHash string `json:"specHash,omitempty"`
	Reason   string `json:"reason"`
	Why      string `json:"why,omitempty"`
	Note     string `json:"note,omitempty"`
	// Question is the note that asks what the task means, if its holder gave
	// it back as unclear, or whether to make it in Parts, if they named the parts
	// that they would make it in.
	Question string          `json:"question,omitempty"`
	Parts    []problems.Part `json:"parts,omitempty"`
	// Upheld says that the tests hold, if this called them wrong and it no longer stands.
	Upheld *Upheld `json:"upheld,omitempty"`
	// Tokens is what the attempt spent, by its holder's own count: what it
	// said when it ended, or at its last heartbeat if that was more.
	Tokens int64 `json:"tokens,omitempty"`
	// StartedAt is when the lease began, and At when it ended.
	StartedAt time.Time `json:"startedAt,omitzero"`
	At        time.Time `json:"at"`

	// decided is what was said to Parts. Only a writer's brief fills it in.
	decided *Decision

	id string // the release's document id, which is its lease's: task-nanos
	// logged is when the log recorded it, and At by the desk's clock.
	logged time.Time
}

func releaseOf(doc dataapi.Doc) Release {
	m := doc.Data
	r := Release{Task: str(m, "task"), Holder: str(m, "holder"), Agent: str(m, "agent"), Model: str(m, "model"),
		For: str(m, "for"), SpecHash: str(m, "specHash"), Reason: str(m, "reason"), Why: str(m, "why"), Note: str(m, "note"),
		Question: str(m, "question"), Parts: partsOf(m), Tokens: tokensOf(m, "tokens"), StartedAt: timeOf(m, "startedAt"), At: timeOf(m, "createdAt"), id: lastSegment(doc.Path),
		logged: bornAt(doc)}
	if r.StartedAt.IsZero() {
		r.StartedAt = claimedAt(r.id) // released before releases said when they began
	}
	return r
}

// began is when the lease began by the log's clock, which orders it with
// what others logged: the desk's own clock only says how long it lasted.
func (r Release) began() time.Time { return r.logged.Add(r.StartedAt.Sub(r.At)) }

// namedWithin is how long the desk keeps a task from whoever gave it back for the task
// that their note names. Past that, any merge brings it back: the note may have meant
// something else, or two tasks may name each other.
const namedWithin = 24 * time.Hour

// withheld says whether the desk keeps a task that was given back from
// whoever gave it back, on the same spec, with the problem's tasks as they are in t.
// Too big stays too big until the spec changes. One that needs another task is worth
// another look once the one that their note names is done, or, if it names none, once
// any has merged that they couldn't have seen. Any other reason was about the attempt, not about
// the task, so it is theirs to take again: one person's agents would leave
// it lying otherwise.
func (r Release) withheld(t tree, now time.Time) bool {
	switch r.Why {
	case WhyTooBig:
		return true
	case WhyNeedsOtherTask:
		if !lastMerged(maps.Values(t.tasks)).After(r.began()) {
			return true
		}
		need := t.named(r.Note, r.Task)
		return need != "" && !t.over(need) && now.Sub(r.logged) < namedWithin
	}
	return false
}

// tries are those of a task's attempts that count against how many it gets on a
// spec. One doesn't if the desk took the task back, if what it handed in passed
// and only stopped fitting in since, or if its agent was stopped or couldn't
// work. Of the latter only as many as the problem allows attempts don't: else a
// machine on which every agent fails could go on with a task for ever.
func (p problem) tries(attempts []Release, verdicts map[string]verdict) []Release {
	stopped := map[string]int{}
	return slices.DeleteFunc(slices.Clone(attempts), func(r Release) bool {
		if r.Why == WhyStopped {
			stopped[r.SpecHash]++
			return stopped[r.SpecHash] <= p.maxAttempts
		}
		overruled := r.Upheld != nil && !r.Upheld.TakenBack
		return r.Reason == ReasonRevoked || overruled || verdicts[r.id].rejected.Unfit()
	})
}

// lastMerged is when the last of a problem's tasks to be done was marked
// done, by the log's clock, or the zero time while none is.
func lastMerged(tasks iter.Seq[dataapi.Doc]) time.Time {
	var last time.Time
	for t := range tasks {
		if str(t.Data, "status") == "done" && t.UpdateTime != nil && t.UpdateTime.After(last) {
			last = *t.UpdateTime
		}
	}
	return last
}

// untold is how many pieces of agents' work on a task ended without a word on what they
// took: tries at its change or its tests, attacks on those, readings of its changes and
// judgments of what was found. A person's own work takes no tokens.
func untold(releases []Release, attacks []dataapi.Doc, readings map[string][]Reading, task string) int {
	n := 0
	for _, r := range releases {
		if r.Agent != "" && r.Tokens == 0 {
			n++
		}
	}
	for _, a := range attacks {
		if tokensOf(a.Data, "tokens") == 0 {
			n++
		}
	}
	for _, rs := range readings {
		for _, r := range rs {
			if r.Task != task {
				continue
			}
			if r.Tokens == 0 {
				n++
			}
			if r.Test != nil && r.Test.Opinion != nil && r.Test.Opinion.Tokens == 0 {
				n++
			}
		}
	}
	return n
}

// claimedAt is when the lease began whose release or hand-in has the
// document id task-nanos, or the zero time.
func claimedAt(id string) time.Time {
	i := strings.LastIndex(id, "-")
	if i < 0 {
		return time.Time{}
	}
	n, err := strconv.ParseInt(id[i+1:], 10, 64)
	if err != nil || n <= 0 {
		return time.Time{}
	}
	return time.Unix(0, n).UTC()
}

type problem struct {
	id string
	// owner is who opened it, and owners are the people whom one of its owners made one
	// too. Ask owns, which knows them all.
	owner  string
	owners []string
	// productOwners are the members who may add items besides its owners.
	productOwners          []string
	members, lockers       []string
	houseAgents            []string
	maxLeases, maxAttempts int
	// budget is the tokens that the work on the problem may take, or 0 for no
	// limit, and budgetPer how often that renews: "" if it doesn't.
	budget    int64
	budgetPer string
	// ownerCounts says that only what the owner, their agents and the house agents take
	// counts against the budget, and not what members do.
	ownerCounts bool
	// lockAfter is the most attacks on a task's tests before the problem's
	// rules lock them, or 0 where only people do. closeGaps says that what gets
	// past them in the last one sends them back to their writer once more.
	lockAfter int
	closeGaps bool
	// branch is the branch that its hand-ins collect on before a release, or
	// "" where they go to the main one. holdMembers says that what members did waits
	// for the owner's yes before it goes there.
	branch      string
	holdMembers bool
	// epics group its tasks, in the order that its file has them.
	epics []problems.Epic
	// untested says that its items go out without locked tests (untested.go).
	untested bool
}

// NoProblem is the desk's answer for a problem that nobody has opened on
// it.
func NoProblem(id string) error { return fmt.Errorf("%w: no problem %s", ErrNotAllowed, id) }

func (d *Desk) problem(ctx context.Context, id string) (problem, error) {
	doc, err := d.Data.Get(ctx, "problems/"+id)
	if err != nil {
		if status(err) == 404 {
			return problem{}, NoProblem(id)
		}
		return problem{}, err
	}
	return problemOf(id, doc.Data), nil
}

// DefaultMaxLeases is how many tasks of a problem one person holds at once
// when the problem doesn't say.
const DefaultMaxLeases = 5

// DefaultMaxAttempts is how many attempts a task's locked spec gets when
// its problem doesn't say: then the desk stops handing the task out, and
// the status feed says it needs a person.
const DefaultMaxAttempts = 5

// triesFor is how many of a locked spec's attempts c gets, together with whoever
// else works for the same person: half for a member, so that nobody uses up all
// that a task has. The problem's owner, who may be the only one there, and its
// house agents get them all.
func (p problem) triesFor(c Caller) int {
	if c.Person == "" || p.owns(c.Person) {
		return p.maxAttempts
	}
	return max(1, p.maxAttempts/2)
}

func problemOf(id string, m map[string]any) problem {
	p := problem{id: id, owner: str(m, "owner"), owners: strs(m, "owners"), productOwners: strs(m, "productOwners"), members: strs(m, "members"), lockers: strs(m, "lockers"),
		houseAgents: strs(m, "houseAgents"), maxLeases: DefaultMaxLeases, maxAttempts: DefaultMaxAttempts, branch: branchOf(m)}
	if n, ok := m["maxLeases"].(float64); ok && n >= 1 {
		p.maxLeases = int(n)
	}
	if n, ok := m["maxAttempts"].(float64); ok && n >= 1 {
		p.maxAttempts = int(n)
	}
	if n, ok := m["budget"].(float64); ok && n >= 1 {
		p.budget = int64(n)
		if per := str(m, "budgetPer"); spanOf(per) > 0 {
			p.budgetPer = per
		}
		p.ownerCounts = str(m, "budgetCounts") == problems.CountsOwner
	}
	if n, ok := m["lockAfterAttacks"].(float64); ok && n >= 1 {
		p.lockAfter = int(n)
		p.closeGaps, _ = m["closeGaps"].(bool)
	}
	if p.branch != "" {
		p.holdMembers, _ = m["holdMembers"].(bool)
	}
	p.epics = epicsOf(m)
	p.untested, _ = m["untested"].(bool)
	return p
}

// owns says whether person is one of the problem's owners: whoever opened it, or somebody
// whom one of its owners made one too. It is false for "", nobody.
func (p problem) owns(person string) bool {
	return person != "" && (person == p.owner || slices.Contains(p.owners, person))
}

// works says whether c may take the problem's tasks.
func (p problem) works(c Caller) bool {
	if c.Person != "" {
		return p.owns(c.Person) || slices.Contains(p.members, c.Person)
	}
	return c.Agent != "" && slices.Contains(p.houseAgents, c.Agent)
}

// plans says whether c, who has the scope for it if they are an agent, may add
// to the problem's tasks, as the rules have it: its owners and its product owners, by
// themselves or with an agent, and its house agents.
func (p problem) plans(c Caller) bool {
	if c.Person != "" {
		return p.owns(c.Person) || slices.Contains(p.productOwners, c.Person)
	}
	return c.Agent != "" && slices.Contains(p.houseAgents, c.Agent)
}

// author is who wrote a spec: the person who did, or whose agent, and the
// agent. A house agent's has no person.
type author struct{ person, agent string }

// authorsOf reads who wrote a spec, and the one that it adds to if there is one,
// the newest first. A spec never changes, so once is enough.
func (d *Desk) authorsOf(ctx context.Context, spec string) ([]author, error) {
	if as, ok := d.authors.Load(spec); ok {
		return as.([]author), nil
	}
	doc, err := d.Data.Get(ctx, "specs/"+spec)
	if err != nil {
		return nil, err
	}
	out := []author{{person: str(doc.Data, "writer"), agent: str(doc.Data, "agent")}}
	if adds := str(doc.Data, "adds"); adds != "" {
		before, err := d.authorsOf(ctx, adds)
		if err != nil {
			return nil, err
		}
		out = append(out, before...)
	}
	d.authors.Store(spec, out)
	return out, nil
}

// theirs says that tests are c's own work, so that somebody else makes the
// change they ask for: c wrote some of them, or acts for who did. The problem's
// owner may have one agent write the tests and another make the change.
func (p problem) theirs(c Caller, by []author) bool {
	return slices.ContainsFunc(by, func(a author) bool {
		return c.Agent != "" && c.Agent == a.agent || c.Person != "" && c.Person == a.person && !p.owns(c.Person)
	})
}

// decides says whether person decides which specs get locked: the owner,
// who names the lockers, or a locker. It is false for "", nobody.
func (p problem) decides(person string) bool {
	return p.owns(person) || person != "" && slices.Contains(p.lockers, person)
}

func (d *Desk) member(ctx context.Context, c Caller, problemID string) (problem, error) {
	p, err := d.problem(ctx, problemID)
	if err != nil {
		return p, err
	}
	if !p.works(c) {
		return p, fmt.Errorf("%w: %s doesn't work on problem %s; its owner adds members", ErrNotAllowed, c, problemID)
	}
	return p, nil
}

func (d *Desk) byProblem(ctx context.Context, collection, problemID string) ([]dataapi.Doc, error) {
	return d.Data.OfProblem(ctx, collection, problemID)
}

// OfProblem lists a problem's documents in a collection, by path. What the client keeps
// of those that never change it doesn't read again, and others may have the same ones: so
// change none of them.
func (c Client) OfProblem(ctx context.Context, collection, problemID string) ([]dataapi.Doc, error) {
	if c.Kept != nil && slices.Contains(neverChange, collection) {
		return c.Kept.ofProblem(ctx, c, collection, problemID)
	}
	return c.Query(ctx, ofProblem(collection, problemID))
}

func ofProblem(collection, problemID string) query.Query {
	return query.Query{Collection: collection, Where: []query.Filter{{Field: "problem", Op: "==", Value: problemID}}}
}

// Next gives the caller a task and a lease on it. A caller that already
// holds a live lease gets that one back: finish it, or give it back,
// before taking another. Otherwise the desk picks, from the open tasks
// that have a locked spec and that nobody holds, one whose pull request
// passed and then stopped merging, or broke something, unless someone has had
// it since, or else the one with the fewest attempts on that spec, then the
// oldest. It skips a task whose tests are the caller's own work, one with a
// hand-in on that spec that passed or waits for its verdict, one someone said
// has a wrong spec until a new spec is locked, one the caller gave back as too
// big, or until another task merges, one whose locked spec has had the
// problem's maxAttempts, which needs a person, and one whose work was turned
// down but is still on the problem's branch, where the next try would start
// from it. When none is left it says what keeps each of them. A lapsed lease is
// released first, and the attempt is kept. Once the work on the problem has
// spent its budget, there is no new task, though a lease already held runs on.
func (d *Desk) Next(ctx context.Context, c Caller, problemID string) (Lease, error) {
	return d.NextOf(ctx, c, problemID, "")
}

// NextOf is Next for a caller that wants a certain task, such as one whose
// change they have ready. They name it as only, and get that one or hear what
// keeps it from them.
func (d *Desk) NextOf(ctx context.Context, c Caller, problemID, only string) (Lease, error) {
	p, err := d.member(ctx, c, problemID)
	if err != nil {
		return Lease{}, err
	}
	now := d.now()
	held, mine, err := d.leased(ctx, c, problemID, now)
	if err != nil {
		return Lease{}, err
	}
	if mine != nil {
		if mine.For != "" || only != "" && only != mine.Task {
			return Lease{}, mine.first()
		}
		return *mine, nil
	}
	releases, err := d.releases(ctx, problemID)
	if err != nil {
		return Lease{}, err
	}
	if err := d.affords(ctx, p, held, releases, now); err != nil {
		return Lease{}, err
	}
	cands, kept, err := d.candidates(ctx, c, p, held, releases, now, only)
	if err != nil {
		return Lease{}, err
	}
	tried := 0
	for _, cd := range cands {
		if cd.spec != "" {
			by, err := d.authorsOf(ctx, cd.spec)
			if err != nil {
				return Lease{}, err
			}
			if p.theirs(c, by) {
				kept.yours++
				continue
			}
		}
		if tried++; tried > maxClaims {
			break
		}
		if tried == 1 {
			if err := d.allows(ctx, c, now); err != nil {
				return Lease{}, err
			}
		}
		if l, ok, err := d.take(ctx, p, c, cd, held, now); err != nil || ok {
			return l, err
		}
	}
	keeps := kept.why(p.maxAttempts)
	switch {
	case tried > 0:
		return Lease{}, fmt.Errorf("%w on problem %s: others took the ones that were; ask again", ErrNoTask, problemID)
	case only == "":
		return Lease{}, fmt.Errorf("%w on problem %s: %s", ErrNoTask, problemID, keeps)
	case len(keeps) == 0:
		return Lease{}, fmt.Errorf("task %s of problem %s isn't open any more", only, problemID)
	case kept.yours > 0: // which waiting doesn't change
		return Lease{}, fmt.Errorf("%w: task %s %s", ErrNotAllowed, only, strings.TrimPrefix(keeps[0], "1 "))
	}
	return Lease{}, fmt.Errorf("%w on problem %s: %s, the one you asked for, %s", ErrNoTask, problemID, only, strings.TrimPrefix(keeps[0], "1 "))
}

// maxClaims is how many tasks the desk tries to claim for one call. More that
// others claim first means that a crowd is at it: let the caller ask again.
const maxClaims = 5

// leased reads who holds a problem's tasks, lapsed leases included that nobody
// has released yet. It stops at the caller's own live lease, if they have one:
// that is mine.
func (d *Desk) leased(ctx context.Context, c Caller, problemID string, now time.Time) (held map[string]Lease, mine *Lease, err error) {
	docs, err := d.byProblem(ctx, "leases", problemID)
	if err != nil {
		return nil, nil, err
	}
	held = map[string]Lease{}
	for _, doc := range docs {
		l, ok, err := d.current(ctx, d.leaseOf(doc), now)
		if err != nil {
			return nil, nil, err
		}
		if !ok {
			continue // released meanwhile
		}
		if lapsed, _ := l.lapsed(now, d.lease()); !lapsed && l.heldBy(c) {
			// The caller's own lease goes back to them, so it must still be
			// in the log as read: one they gave back a moment ago can still
			// show here.
			if l, ok, err = d.live(ctx, l); err != nil {
				return nil, nil, err
			}
			if !ok {
				continue
			}
			if lapsed, _ := l.lapsed(now, d.lease()); !lapsed && l.heldBy(c) {
				return held, &l, nil
			}
		}
		held[l.Task] = l
	}
	return held, nil, nil
}

// first refuses its holder other work, since one agent does one thing at a
// time.
func (l Lease) first() error {
	todo, end := "make its change", "hand it in with desk_handin"
	if l.For == ForTests {
		todo, end = "write its tests", "publish them with desk_publish"
	}
	return fmt.Errorf("%w: you have task %s to %s; %s, or give it back with desk_release", ErrBusy, l.Task, todo, end)
}

// releases are how a problem's leases ended.
func (d *Desk) releases(ctx context.Context, problemID string) ([]Release, error) {
	docs, err := d.byProblem(ctx, "releases", problemID)
	if err != nil {
		return nil, err
	}
	out := make([]Release, len(docs))
	for i, doc := range docs {
		out[i] = releaseOf(doc)
	}
	return out, d.uphold(ctx, problemID, out)
}

// take claims a task for the caller, once the lease on it that lapsed is
// released. It is false when somebody else claimed it first.
func (d *Desk) take(ctx context.Context, p problem, c Caller, cd candidate, held map[string]Lease, now time.Time) (Lease, bool, error) {
	if l, ok := held[cd.task]; ok {
		if err := d.lapse(ctx, l, now); err != nil && status(err) != 404 && status(err) != 409 {
			return Lease{}, false, err
		}
	}
	l, err := d.claim(ctx, p, c, cd, now, false)
	if path, _ := conflict(err); path == holderPath(p.id, c.holder()) {
		// The count exists, but the projection hadn't shown it yet.
		l, err = d.claim(ctx, p, c, cd, now, true)
	}
	switch {
	case err == nil:
		return l, true, nil
	case status(err) == 409:
		return Lease{}, false, nil
	case status(err) == 403:
		return Lease{}, false, fmt.Errorf("%w: %s holds %d leases on problem %s, its limit; finish or give one back", ErrAtLimit, c, p.maxLeases, p.id)
	}
	return Lease{}, false, err
}

// kept counts what keeps a problem's open tasks from a caller.
type kept struct {
	inParts, waits, noLock, held, checking, verified, wrongSpec, attempts, yourTries, tooBig, needsOther, leaving, yours int
}

// why says it in a sentence's second half, each kind for itself.
func (k kept) why(maxAttempts int) tally {
	var of tally
	of.count(k.inParts, "is made in parts", "are made in parts")
	of.count(k.waits, "waits for another part of its item", "wait for other parts of their items")
	of.count(k.noLock, "has no locked tests yet", "have no locked tests yet")
	of.count(k.held, "is being worked on", "are being worked on")
	of.count(k.checking, "is being checked", "are being checked")
	of.count(k.verified, "passed and waits for its merge", "passed and wait for their merge")
	of.count(k.wrongSpec, "needs a new spec, since an attempt or its demo found its spec wrong", "need a new spec, since an attempt or their demo found their spec wrong")
	attempts := fmt.Sprintf("%d attempts", maxAttempts)
	if maxAttempts == 1 {
		attempts = "1 attempt"
	}
	of.count(k.attempts, "had its "+attempts+" and needs a new spec", "had their "+attempts+" and need a new spec")
	of.count(k.yourTries, "is for somebody else to try now, after your tries", "are for somebody else to try now, after your tries")
	of.count(k.tooBig, "you gave back as too big", "you gave back as too big")
	of.count(k.needsOther, "you gave back until another task merges", "you gave back until another task merges")
	of.count(k.leaving, "waits until its last change, which doesn't count any more, is off the branch", "wait until their last changes, which don't count any more, are off the branch")
	of.count(k.yours, "has tests that you or your person wrote, so somebody else makes its change", "have tests that you or your person wrote, so somebody else makes their changes")
	return of
}

// tally says what becomes of a problem's open tasks, each kind with how many
// there are of it.
type tally []string

func (t *tally) count(n int, one, many string) {
	switch {
	case n == 1:
		*t = append(*t, "1 "+one)
	case n > 1:
		*t = append(*t, fmt.Sprintf("%d %s", n, many))
	}
}

func (t tally) String() string {
	if len(t) == 0 {
		return "it has no open tasks"
	}
	return "of its open tasks, " + strings.Join(t, ", ")
}

type candidate struct {
	task, spec, specHash string
	// what is what the lease is for, as in Lease.For.
	what string
	// finished says that a hand-in on it passed and only stopped fitting in
	// since, and that nobody has taken it on after that.
	finished bool
	attempts int
	created  time.Time
}

// candidates are the open tasks that the caller may take, the one to take
// first in front, and what keeps the others. If they want only a certain one, it
// looks at no other.
func (d *Desk) candidates(ctx context.Context, c Caller, p problem, held map[string]Lease, releases []Release, now time.Time, only string) ([]candidate, kept, error) {
	var k kept
	tasks, err := d.byProblem(ctx, "tasks", p.id)
	if err != nil {
		return nil, k, err
	}
	if only != "" && !slices.ContainsFunc(tasks, func(t dataapi.Doc) bool { return lastSegment(t.Path) == only }) {
		return nil, k, fmt.Errorf("problem %s has no task %s", p.id, only)
	}
	locks, err := d.byProblem(ctx, "locks", p.id)
	if err != nil {
		return nil, k, err
	}
	handins, verdicts, err := d.handins(ctx, p.id)
	if err != nil {
		return nil, k, err
	}
	on, err := d.onBranch(ctx, p)
	if err != nil {
		return nil, k, err
	}
	var answers map[string]*DemoAnswer
	if p.branch != "" {
		if answers, err = d.demoAnswers(ctx, p.id); err != nil {
			return nil, k, err
		}
	}
	wrong := notMeant(answers, handins)
	locked, of := newestLocks(locks), treeOf(tasks)
	var cands []candidate
	for _, t := range tasks {
		id := lastSegment(t.Path)
		if str(t.Data, "status") != "open" || only != "" && id != only {
			continue
		}
		switch {
		case of.over(id): // with its parts
			continue
		case of.inParts(id):
			k.inParts++
			continue
		case !of.wanted(id):
			k.waits++
			continue
		}
		lock, ok := locked[id]
		hash := str(lock.Data, "specHash")
		if !ok {
			if hash = p.untestedHash(t); hash == "" {
				k.noLock++
				continue
			}
		}
		switch judged(hash, handins[id], verdicts) {
		case StateVerified:
			k.verified++
			continue
		case StateChecking:
			k.checking++
			continue
		}
		if l, ok := held[id]; ok {
			if lapsed, _ := l.lapsed(now, d.lease()); !lapsed {
				k.held++
				continue
			}
		}
		// Without tests, what was sent back stays there, and the next change puts it right.
		if _, ok := on.of(id); ok && !p.untested {
			k.leaving++
			continue
		}
		cd := candidate{task: id, spec: str(lock.Data, "spec"), specHash: hash, created: taskCreated(t)}
		// keeps is why someone gave it back, if that keeps it from the caller,
		// and last when a lease on it last ended.
		var keeps string
		var last time.Time
		var had []Release
		for _, r := range releases {
			if r.Task == id && r.SpecHash == hash {
				had, last = append(had, r), latest(last, r.logged)
			}
		}
		theirs := 0
		for _, r := range p.tries(had, verdicts) {
			cd.attempts++
			if r.Holder == c.holder() {
				theirs++
			}
			if r.callsWrong() || r.Holder == c.holder() && r.withheld(of, now) {
				keeps = r.Why
			}
		}
		r := verdicts[startsFrom(hash, handins[id], verdicts)].rejected
		cd.finished = r != nil && r.At.After(last)
		switch {
		case keeps == WhySpecSeemsWrong, wrong[hash] != nil:
			k.wrongSpec++
		case cd.attempts >= p.maxAttempts:
			k.attempts++
		case theirs >= p.triesFor(c) && !cd.finished: // what passed once only has to be brought up to date
			k.yourTries++
		case keeps == WhyTooBig:
			k.tooBig++
		case keeps == WhyNeedsOtherTask:
			k.needsOther++
		default:
			cands = append(cands, cd)
		}
	}
	slices.SortFunc(cands, func(a, b candidate) int {
		if a.finished != b.finished {
			if a.finished {
				return -1
			}
			return 1
		}
		return cmp.Or(cmp.Compare(a.attempts, b.attempts), a.created.Compare(b.created), strings.Compare(a.task, b.task))
	})
	return cands, k, nil
}

// taskCreated is when a task was created, as its document says, or else as
// the Data API recorded it.
func taskCreated(t dataapi.Doc) time.Time {
	if at := timeOf(t.Data, "createdAt"); !at.IsZero() {
		return at
	}
	if t.CreateTime != nil {
		return *t.CreateTime
	}
	return time.Time{}
}

// latestLocks maps each task to the spec hash of its newest lock.
func latestLocks(locks []dataapi.Doc) map[string]string {
	out := map[string]string{}
	for task, l := range newestLocks(locks) {
		out[task] = str(l.Data, "specHash")
	}
	return out
}

// newestLocks maps each task to its newest lock.
func newestLocks(locks []dataapi.Doc) map[string]dataapi.Doc {
	newest := map[string]dataapi.Doc{}
	for _, doc := range locks {
		task := str(doc.Data, "task")
		if cur, ok := newest[task]; !ok || lockedAt(doc).After(lockedAt(cur)) {
			newest[task] = doc
		}
	}
	return newest
}

// lockedAt is when a lock was made.
func lockedAt(lock dataapi.Doc) time.Time {
	if t := timeOf(lock.Data, "createdAt"); !t.IsZero() || lock.CreateTime == nil {
		return t
	}
	return *lock.CreateTime
}

// claim creates the lease and counts it against the holder in one batch,
// so the rules' cap on the count holds. counted says the holder's count
// exists, whatever the projection shows.
func (d *Desk) claim(ctx context.Context, p problem, c Caller, cd candidate, now time.Time, counted bool) (Lease, error) {
	h := c.holder()
	hp := holderPath(p.id, h)
	hw := dataapi.BatchWrite{Op: "update", Path: hp, Transforms: []dataapi.Transform{{Field: "claimed", Op: "increment", Value: 1}}}
	if !counted {
		if _, err := d.Data.Get(ctx, hp); status(err) == 404 {
			hw = dataapi.BatchWrite{Op: "create", Path: hp, Data: map[string]any{"problem": p.id, "holder": h, "claimed": 1, "released": 0}}
		} else if err != nil {
			return Lease{}, err
		}
	}
	l := Lease{Problem: p.id, Task: cd.task, Holder: h, Agent: c.Agent, For: cd.what, SpecHash: cd.specHash, ClaimedAt: now,
		ExpiresAt: now.Add(d.lease()), HoldEndsAt: now.Add(d.maxHold())}
	if l.ExpiresAt.After(l.HoldEndsAt) {
		l.ExpiresAt = l.HoldEndsAt
	}
	if c.Agent != "" {
		l.Model = c.Model
	}
	data := map[string]any{"problem": p.id, "task": cd.task, "holder": h,
		"expiresAt": stamp(l.ExpiresAt), "heartbeatAt": stamp(now), "createdAt": stamp(now)}
	for k, v := range map[string]string{"agent": c.Agent, "model": l.Model, "for": cd.what, "specHash": cd.specHash} {
		if v != "" {
			data[k] = v
		}
	}
	res, err := d.Data.Commit(ctx, dataapi.BatchWrite{Op: "create", Path: "leases/" + cd.task, Data: data}, hw)
	if err != nil {
		return Lease{}, err
	}
	if len(res.Writes) > 0 {
		l.version = res.Writes[0].Version
	}
	d.moved(p.id)
	return l, nil
}

// Heartbeat keeps the caller's lease on a task for another lease period,
// never past its maximum hold, and records what the caller is doing, unless
// it doesn't say, and, when it is more than the lease has, the tokens the
// attempt has spent so far by the caller's own count.
func (d *Desk) Heartbeat(ctx context.Context, c Caller, task, note string, tokens int64) (Lease, error) {
	if err := checkTokens(tokens); err != nil {
		return Lease{}, err
	}
	var hb Lease
	err := d.onHeld(ctx, c, task, func(l Lease) error {
		now := d.now()
		if lapsed, why := l.lapsed(now, d.lease()); lapsed {
			return fmt.Errorf("%w (%s): ask for the next one", ErrLapsed, why)
		}
		l.ExpiresAt = now.Add(d.lease())
		if l.ExpiresAt.After(l.HoldEndsAt) {
			l.ExpiresAt = l.HoldEndsAt
		}
		data := map[string]any{"expiresAt": stamp(l.ExpiresAt), "heartbeatAt": stamp(now)}
		mask := []string{"expiresAt", "heartbeatAt"}
		if n := clip(note); n != "" {
			l.Note, data["note"], mask = n, n, append(mask, "note")
		}
		// A count only grows: one sent out of order doesn't take back
		// tokens a later heartbeat said were spent.
		if tokens > l.Tokens {
			l.Tokens, data["tokens"], mask = tokens, tokens, append(mask, "tokens")
		}
		res, err := d.Data.Commit(ctx, dataapi.BatchWrite{Op: "update", Path: "leases/" + task, Data: data,
			UpdateMask: mask, IfVersion: ptr(l.version)})
		if err != nil {
			return err
		}
		l.version = res.Writes[0].Version
		hb = l
		return nil
	})
	return hb, err
}

// tries bounds how often the desk reads a lease again after a conflict.
const tries = 4

// onHeld runs fn on the caller's lease on task. The lease is read from the
// projection, which can be behind the log; when fn's write conflicts on
// the lease, onHeld reads it again at the version the conflict names and
// runs fn again, so a stale read never fails a heartbeat or a release.
func (d *Desk) onHeld(ctx context.Context, c Caller, task string, fn func(Lease) error) error {
	var at uint64
	for range tries {
		l, err := d.leaseOn(ctx, task, at)
		ok := err == nil
		if ok {
			l, ok, err = d.current(ctx, l, d.now())
		}
		switch {
		case err != nil && !errors.Is(err, ErrNotHolder):
			return err
		case !ok:
			return d.nobodyHolds(ctx, c, task)
		case !l.heldBy(c):
			return fmt.Errorf("%w: task %s is held by someone else", ErrNotHolder, task)
		}
		err = fn(l)
		path, v := conflict(err)
		if path != "leases/"+task || v == 0 {
			return err
		}
		at = v
	}
	return fmt.Errorf("the lease on %s kept changing; try again", task)
}

// Release gives the caller's task back, with why, so the next person or
// agent to take it knows. spec_seems_wrong keeps the task off the desk
// until someone locks a new spec, and tells its owner and lead through the
// release they watch for. Someone who writes the task's tests has reasons of
// their own (WriterWhys).
//
// Someone who can't tell what the task asks for (unclear) says in the note what
// a person has to decide. That is a question on the problem's board, and the
// task waits for the answer. Release returns the question's id.
//
// tokens is what the attempt spent, by the caller's own count; the release
// records it, or the count from the lease's last heartbeat if that was
// more.
func (d *Desk) Release(ctx context.Context, c Caller, task, why, note string, tokens int64) (question string, err error) {
	if !slices.Contains(Whys, why) && !slices.Contains(WriterWhys, why) && why != WhyStopped {
		return "", wantWhy(why, Whys)
	}
	if err := checkTokens(tokens); err != nil {
		return "", err
	}
	err = d.onHeld(ctx, c, task, func(l Lease) (err error) {
		whys := Whys
		if l.For == ForTests {
			whys = WriterWhys
		}
		switch {
		case !slices.Contains(whys, why) && why != WhyStopped:
			return wantWhy(why, whys)
		case why == WhyUnclear:
			question, err = d.endAsking(ctx, c, l, note, tokens)
		default:
			err = d.end(ctx, l, ReasonGaveUp, why, clip(note), tokens, d.now())
		}
		if err != nil {
			return err
		}
		d.Visited(ctx, c, l.Problem, Visit{Did: DidGiveBack, Task: l.Task})
		return nil
	})
	return question, err
}

func wantWhy(why string, whys []string) error {
	return fmt.Errorf("why %q: want one of %s", why, strings.Join(whys, ", "))
}

// Held returns the caller's live lease on task.
func (d *Desk) Held(ctx context.Context, c Caller, task string) (Lease, error) {
	var held Lease
	err := d.onHeld(ctx, c, task, func(l Lease) error {
		if lapsed, why := l.lapsed(d.now(), d.lease()); lapsed {
			return fmt.Errorf("%w (%s): ask for the next one", ErrLapsed, why)
		}
		held = l
		return nil
	})
	return held, err
}

// Finish ends the caller's lease because it handed the task in, with the
// tokens the attempt spent as Release takes them.
func (d *Desk) Finish(ctx context.Context, c Caller, task, note string, tokens int64) error {
	if err := checkTokens(tokens); err != nil {
		return err
	}
	return d.onHeld(ctx, c, task, func(l Lease) error {
		return d.end(ctx, l, ReasonDone, "", clip(note), tokens, d.now())
	})
}

// Sweep releases every lapsed lease on a problem, as expired, so its tasks
// go back on the desk with the attempt recorded, and as revoked every lease on
// a task that was closed, or for tests that it needs no more. It returns how
// many it released. The desk runs it on a timer; Next also lapses a lease before
// handing its task out again.
func (d *Desk) Sweep(ctx context.Context, problemID string) (int, error) {
	docs, err := d.byProblem(ctx, "leases", problemID)
	if err != nil {
		return 0, err
	}
	return d.sweep(ctx, docs)
}

// SweepAll releases the leases on every problem that Sweep does on one. The
// desk runs it on a timer.
func (d *Desk) SweepAll(ctx context.Context) (int, error) {
	docs, err := d.Data.Query(ctx, query.Query{Collection: "leases"})
	if err != nil {
		return 0, err
	}
	return d.sweep(ctx, docs)
}

func (d *Desk) sweep(ctx context.Context, docs []dataapi.Doc) (int, error) {
	now, n := d.now(), 0
	writing := map[string]bool{} // the problems with a task whose tests somebody writes
	for _, doc := range docs {
		l, end := d.leaseOf(doc), d.lapse
		if lapsed, _ := l.lapsed(now, d.lease()); !lapsed {
			t, err := d.Data.Get(ctx, "tasks/"+l.Task)
			if err != nil {
				return n, err
			}
			if str(t.Data, "status") != "closed" {
				if l.For == ForTests {
					writing[l.Problem] = true
				}
				continue
			}
			end = d.revoke
		}
		switch err := end(ctx, l, now); {
		case err == nil:
			n++
		case status(err) == 404, status(err) == 409:
			// Released or renewed meanwhile.
		default:
			return n, err
		}
	}
	for _, id := range slices.Sorted(maps.Keys(writing)) {
		more, err := d.settle(ctx, id)
		if n += more; err != nil {
			return n, err
		}
	}
	return n, nil
}

func (d *Desk) lapse(ctx context.Context, l Lease, now time.Time) error {
	_, why := l.lapsed(now, d.lease())
	if err := d.end(ctx, l, ReasonExpired, "", why, 0, now); err != nil {
		return err
	}
	if err := d.lapsed(ctx, l); err != nil {
		slog.WarnContext(ctx, "where an agent is, not noted", "problem", l.Problem, "agent", l.Agent, "err", err)
	}
	return nil
}

// end deletes a lease and records its release in one batch, so the
// holder's count of released leases moves with it.
func (d *Desk) end(ctx context.Context, l Lease, reason, why, note string, tokens int64, now time.Time) error {
	_, err := d.Data.Commit(ctx, l.ending(map[string]string{"reason": reason, "why": why, "note": note}, tokens, now)...)
	if err == nil {
		d.moved(l.Problem)
	}
	return err
}

// ending are the writes that end a lease, with what its release says of that.
func (l Lease) ending(says map[string]string, tokens int64, now time.Time) []dataapi.BatchWrite {
	r := map[string]any{"problem": l.Problem, "task": l.Task, "holder": l.Holder,
		"startedAt": stamp(l.ClaimedAt), "createdAt": stamp(now)}
	for _, of := range []map[string]string{{"agent": l.Agent, "model": l.Model, "for": l.For, "specHash": l.SpecHash}, says} {
		for k, v := range of {
			if v != "" {
				r[k] = v
			}
		}
	}
	if n := max(tokens, l.Tokens); n > 0 {
		r["tokens"] = n
	}
	return []dataapi.BatchWrite{{Op: "delete", Path: "leases/" + l.Task, IfVersion: ptr(l.version)},
		{Op: "create", Path: "releases/" + l.attemptID(), Data: r},
		{Op: "update", Path: holderPath(l.Problem, l.Holder), Transforms: []dataapi.Transform{{Field: "released", Op: "increment", Value: 1}}}}
}

// current makes sure a lease that reads as lapsed has: the projection can
// be behind a heartbeat, so the desk asks the log whether the lease moved
// since it was read, and reads it again if it did. A lease that reads as
// live is returned as it is, since every write to it is conditional on
// its version. ok is false when the lease is gone.
func (d *Desk) current(ctx context.Context, l Lease, now time.Time) (Lease, bool, error) {
	if lapsed, _ := l.lapsed(now, d.lease()); !lapsed {
		return l, true, nil
	}
	p := "leases/" + l.Task
	err := d.Data.Check(ctx, dataapi.ReadVersion{Path: p, Version: l.version})
	path, v := conflict(err)
	if err == nil || path != p || v == 0 {
		return l, err == nil, err
	}
	doc, err := d.Data.GetAt(ctx, p, v)
	if status(err) == 404 {
		return Lease{}, false, nil
	}
	if err != nil {
		return Lease{}, false, err
	}
	return d.leaseOf(doc), true, nil
}

// live asks the log whether a lease is still at the version read, and
// reads it again if it moved. ok is false when the lease is gone.
func (d *Desk) live(ctx context.Context, l Lease) (Lease, bool, error) {
	p := "leases/" + l.Task
	err := d.Data.Check(ctx, dataapi.ReadVersion{Path: p, Version: l.version})
	if err == nil {
		return l, true, nil
	}
	path, v := conflict(err)
	if path != p {
		return Lease{}, false, err
	}
	if v == 0 {
		return Lease{}, false, nil
	}
	doc, err := d.Data.GetAt(ctx, p, v)
	if status(err) == 404 {
		return Lease{}, false, nil
	}
	if err != nil {
		return Lease{}, false, err
	}
	return d.leaseOf(doc), true, nil
}

// leaseOn reads the lease on task, once the projection has applied
// minVersion, or says ErrNotHolder if nobody has one. The projection lags the
// log, so a lease granted a moment ago may not be there yet: a missing one is
// checked against the log, and read again at the version the log names.
func (d *Desk) leaseOn(ctx context.Context, task string, minVersion uint64) (Lease, error) {
	p := "leases/" + task
	doc, err := d.Data.GetAt(ctx, p, minVersion)
	if status(err) == 404 {
		err = d.Data.Check(ctx, dataapi.ReadVersion{Path: p})
		path, v := conflict(err)
		switch {
		case err == nil:
			return Lease{}, ErrNotHolder
		case path == p && v > 0:
			doc, err = d.Data.GetAt(ctx, p, v)
		}
	}
	if status(err) == 404 {
		return Lease{}, ErrNotHolder
	}
	if err != nil {
		return Lease{}, err
	}
	return d.leaseOf(doc), nil
}

// graveyard lists how earlier attempts at a task ended, oldest first, read
// with as's credentials, so the rules decide who sees them.
func (d *Desk) graveyard(ctx context.Context, task string) ([]Release, error) {
	docs, err := d.Data.Query(ctx, query.Query{Collection: "releases", Where: []query.Filter{{Field: "task", Op: "==", Value: task}}})
	if err != nil {
		return nil, err
	}
	out := make([]Release, 0, len(docs))
	for _, doc := range docs {
		out = append(out, releaseOf(doc))
	}
	slices.SortFunc(out, func(a, b Release) int { return a.At.Compare(b.At) })
	if len(docs) == 0 {
		return out, nil
	}
	return out, d.uphold(ctx, str(docs[0].Data, "problem"), out)
}

// holderPath names a holder's count on a problem. The holder is hashed, as
// a house agent's name is not a document id.
func holderPath(problemID, holder string) string {
	h := sha256.Sum256([]byte(holder))
	return "holders/" + problemID + "-" + hex.EncodeToString(h[:8])
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

func str(m map[string]any, k string) string {
	s, _ := m[k].(string)
	return s
}

func strs(m map[string]any, k string) []string {
	var out []string
	if a, ok := m[k].([]any); ok {
		for _, v := range a {
			if s, ok := v.(string); ok {
				out = append(out, s)
			}
		}
	}
	return out
}

func timeOf(m map[string]any, k string) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, str(m, k))
	return t
}

func lastSegment(path string) string { return path[strings.LastIndex(path, "/")+1:] }

// clip trims a note to the length the contracts allow, and leaves out what nobody would
// see in it.
func clip(s string) string {
	s = strings.TrimSpace(problems.Seen(s))
	for utf8.RuneCountInString(s) > maxNote {
		_, size := utf8.DecodeLastRuneInString(s)
		s = s[:len(s)-size]
	}
	return s
}
