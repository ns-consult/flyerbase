package desk

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/problems"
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
	StateMerged   = "merged"           // the task is done
	StateClosed   = "closed"           // the task was closed without being done
)

// States are a task's states, in the order a map shows them.
var States = []string{StateNoLock, StateOpen, StateLeased, StateChecking, StateVerified, StateMerged, StateClosed}

// Seat kinds: whose work an attempt is.
const (
	SeatHouse  = "house"  // one of the problem's house agents, as itself
	SeatOwn    = "own"    // an agent a person connected, working for them
	SeatPerson = "person" // a person, with no agent
)

// Why a task needs a person.
const (
	// NeedsSpec: nobody has drafted a spec for the task, or the card on its
	// newest spec says it can't be locked.
	NeedsSpec = "no-spec"
	// NeedsLock: the card on its newest spec says it can be locked, and it
	// waits for a person to lock it.
	NeedsLock = "lock-waiting"
	// NeedsSpecFix: an attempt gave the task back saying its locked spec
	// seems wrong, so the desk doesn't hand it out.
	NeedsSpecFix = "spec-seems-wrong"
	// NeedsOverAttempts: its locked spec has had the problem's
	// maxAttempts, so the desk doesn't hand it out.
	NeedsOverAttempts = "over-attempts"
)

// Status is a problem's status feed.
type Status struct {
	Problem    string `json:"problem"`
	Title      string `json:"title"`
	Visibility string `json:"visibility"`
	// MaxAttempts is how many attempts a task's locked spec gets before the
	// desk stops handing the task out.
	MaxAttempts int `json:"maxAttempts"`
	// Counts are how many tasks are in each state, every state listed, and
	// NeedYou how many tasks need a person.
	Counts  map[string]int `json:"counts"`
	NeedYou int            `json:"needYou"`
	// Tasks are the problem's tasks, oldest first.
	Tasks []TaskStatus `json:"tasks"`
	// At is when the desk read it.
	At time.Time `json:"at"`
}

// TaskStatus is one task in the status feed.
type TaskStatus struct {
	Task  string `json:"task"`
	Title string `json:"title"`
	// Status is the task's own, open, done or closed, and State where it
	// stands on the map.
	Status string `json:"status"`
	State  string `json:"state"`
	// Area is the label its spec groups it under: its locked spec's, or
	// its newest spec's while none is locked.
	Area string `json:"area,omitempty"`
	// Spec and SpecHash are the spec its newest lock names.
	Spec     string    `json:"spec,omitempty"`
	SpecHash string    `json:"specHash,omitempty"`
	Holder   *Holder   `json:"holder,omitempty"`
	Attempts []Attempt `json:"attempts,omitempty"`
	// Attention says why the task needs a person, when it does. Its state
	// stays what it is: a task can be open and need a person at once.
	Attention []Attention `json:"attention,omitempty"`

	created time.Time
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
	// Doing is what they said at their last heartbeat.
	Doing string `json:"doing,omitempty"`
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
	// Handin is the hand-in's document id and Patch its pull request.
	// Verdict is the checker's outcome, pass or fail, and empty while it
	// checks.
	Handin   string `json:"handin,omitempty"`
	Patch    string `json:"patch,omitempty"`
	Verdict  string `json:"verdict,omitempty"`
	Verified bool   `json:"verified,omitempty"`
}

// Attention is why a task needs a person, and what would fix it.
type Attention struct {
	Reason string `json:"reason"`
	Detail string `json:"detail"`
	Fix    string `json:"fix,omitempty"`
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
	p := problemOf(problemID, pd.Data)
	b, err := d.board(ctx, problemID)
	if err != nil {
		return Status{}, err
	}
	var docs [4][]dataapi.Doc
	for i, collection := range []string{"leases", "releases", "handins", "verdicts"} {
		if docs[i], err = d.byProblem(ctx, collection, problemID); err != nil {
			return Status{}, err
		}
	}
	now := d.now()
	held := map[string]Lease{}
	for _, doc := range docs[0] {
		// A lapsed lease's task is free: Next would hand it out.
		if l := d.leaseOf(doc); !lapsedAt(l, now, d.lease()) {
			held[l.Task] = l
		}
	}
	releases := map[string][]Release{}
	for _, doc := range docs[1] {
		r := releaseOf(doc)
		releases[r.Task] = append(releases[r.Task], r)
	}
	handins := map[string][]dataapi.Doc{}
	for _, doc := range docs[2] {
		handins[str(doc.Data, "task")] = append(handins[str(doc.Data, "task")], doc)
	}
	verdicts := map[string]string{} // hand-in id -> outcome
	for _, doc := range docs[3] {
		verdicts[str(doc.Data, "handin")] = str(doc.Data, "outcome")
	}

	st := Status{Problem: problemID, Title: str(pd.Data, "title"), Visibility: cmp.Or(str(pd.Data, "visibility"), "members"),
		MaxAttempts: p.maxAttempts, Counts: map[string]int{}, Tasks: []TaskStatus{}, At: now}
	for _, s := range States {
		st.Counts[s] = 0
	}
	locks := newestLocks(b.locks)
	for id, t := range b.tasks {
		ts := TaskStatus{Task: id, Title: str(t.Data, "title"), Status: str(t.Data, "status"), created: taskCreated(t)}
		spec, ok := b.newest[id]
		if lock, locked := locks[id]; locked {
			ts.Spec, ts.SpecHash = str(lock.Data, "spec"), str(lock.Data, "specHash")
			spec, ok = b.specs[ts.Spec]
		}
		if ok {
			ts.Area = areaOf(spec)
		}
		if l, ok := held[id]; ok {
			ts.Holder = &Holder{Holder: l.Holder, Agent: l.Agent, Model: l.Model, Seat: seatOf(l.Holder, l.Agent),
				Since: l.ClaimedAt, ExpiresAt: l.ExpiresAt, HoldEndsAt: l.HoldEndsAt, Doing: l.Note}
		}
		ts.Attempts = attempts(releases[id], handins[id], verdicts, c)
		ts.State = ts.state(handins[id], verdicts)
		if ts.State == StateOpen || ts.State == StateNoLock {
			ts.Attention = b.attention(ts, releases[id], p.maxAttempts)
		}
		st.Counts[ts.State]++
		if len(ts.Attention) > 0 {
			st.NeedYou++
		}
		st.Tasks = append(st.Tasks, ts)
	}
	slices.SortFunc(st.Tasks, func(x, y TaskStatus) int {
		return cmp.Or(x.created.Compare(y.created), strings.Compare(x.Task, y.Task))
	})
	return st, nil
}

func lapsedAt(l Lease, now time.Time, lease time.Duration) bool {
	lapsed, _ := l.lapsed(now, lease)
	return lapsed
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

// attempts are a task's ended leases, oldest first, each with the hand-in
// it ended with: the desk names a hand-in after its lease, task-nanos, as
// it does the release that ends it. A hand-in with no release, whose lease
// didn't end or that someone made without the desk, is an attempt of its
// own, which shows only with its hand-in.
func attempts(rs []Release, hs []dataapi.Doc, verdicts map[string]string, c Caller) []Attempt {
	byID := map[string]dataapi.Doc{}
	for _, h := range hs {
		byID[lastSegment(h.Path)] = h
	}
	var out []Attempt
	for _, r := range rs {
		a := Attempt{Holder: r.Holder, Agent: r.Agent, Model: r.Model, Seat: seatOf(r.Holder, r.Agent), SpecHash: r.SpecHash,
			Started: r.StartedAt, Ended: r.At, Outcome: r.Reason, Why: r.Why, Note: r.Note}
		if h, ok := byID[r.id]; ok {
			delete(byID, r.id)
			a.handIn(r.id, h, verdicts[r.id], c)
		}
		out = append(out, a)
	}
	for id, h := range byID {
		holder, agent := str(h.Data, "author"), str(h.Data, "agent")
		if holder == "" {
			holder = "agent:" + agent
		}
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
func (a *Attempt) handIn(id string, h dataapi.Doc, verdict string, c Caller) bool {
	verified, _ := h.Data["verified"].(bool)
	verified = verified || verdict == "pass"
	if !verified && !c.made(h) {
		return false
	}
	a.Handin, a.Patch, a.Verdict, a.Verified = id, str(h.Data, "patch"), verdict, verified
	return true
}

// state is where the task stands on the map. Hand-ins count only on its
// locked spec: one on a spec that a newer lock replaced doesn't.
func (ts TaskStatus) state(hs []dataapi.Doc, verdicts map[string]string) string {
	switch ts.Status {
	case "closed":
		return StateClosed
	case "done":
		return StateMerged
	}
	if ts.SpecHash == "" {
		return StateNoLock
	}
	checking := false
	for _, h := range hs {
		if str(h.Data, "specHash") != ts.SpecHash {
			continue
		}
		v := verdicts[lastSegment(h.Path)]
		if verified, _ := h.Data["verified"].(bool); verified || v == "pass" {
			return StateVerified
		}
		checking = checking || v == ""
	}
	switch {
	case checking:
		return StateChecking
	case ts.Holder != nil:
		return StateLeased
	}
	return StateOpen
}

// attention is why a task that is open or waits for a lock needs a person.
// A newer spec that is ready to lock fixes whatever its locked spec needs,
// so then the task needs only that lock.
func (b *board) attention(ts TaskStatus, rs []Release, maxAttempts int) []Attention {
	newest, drafted := b.newest[ts.Task]
	if ts.SpecHash == "" {
		if !drafted {
			return []Attention{{Reason: NeedsSpec, Detail: "Nobody has drafted a spec for it yet.",
				Fix: "Draft its spec: tests that fail on the base and pass once the task is done."}}
		}
		return b.toLock(newest)
	}
	var out []Attention
	tries := 0
	for _, r := range rs {
		if r.SpecHash != ts.SpecHash {
			continue
		}
		tries++
		if r.Why == WhySpecSeemsWrong {
			detail := r.Holder + " gave it back saying its spec seems wrong."
			if r.Note != "" {
				detail = fmt.Sprintf("%s gave it back saying its spec seems wrong: %s", r.Holder, r.Note)
			}
			out = append(out, Attention{Reason: NeedsSpecFix, Detail: detail,
				Fix: "Read its note, then draft and lock a fixed spec. The desk doesn't hand the task out until then."})
		}
	}
	if tries >= maxAttempts {
		n := fmt.Sprintf("%d attempts", tries)
		if tries == 1 {
			n = "1 attempt"
		}
		out = append(out, Attention{Reason: NeedsOverAttempts,
			Detail: fmt.Sprintf("Its locked spec has had %s, and the problem allows %d.", n, maxAttempts),
			Fix:    "Read the attempts' notes, then split the task or lock a fixed spec, or raise the problem's maxAttempts."})
	}
	if len(out) > 0 && len(b.locked[lastSegment(newest.Path)]) == 0 {
		if fix := b.toLock(newest); len(fix) > 0 && fix[0].Reason == NeedsLock {
			return fix
		}
	}
	return out
}

// toLock is what a spec nobody has locked needs: a lock, if the card on it
// says it can be locked, or a new spec, if the card says it can't. Until
// its card is written it needs nobody, as the lock assistant and the
// checker go first.
func (b *board) toLock(spec dataapi.Doc) []Attention {
	id := lastSegment(spec.Path)
	cs := b.cards[id]
	switch {
	case len(cs) == 0:
		return nil
	case !cs[0].lockable:
		return []Attention{{Reason: NeedsSpec, Detail: fmt.Sprintf("The card on its newest spec, %s, blocks locking: %s", id, firstBlocking(cs[0].body)),
			Fix: "Draft a new spec that fixes what the card found."}}
	}
	return []Attention{{Reason: NeedsLock, Detail: fmt.Sprintf("Its spec %s is ready to lock, at %s risk.", id, cs[0].risk),
		Fix: "Lock it in the lock queue: on the Tests to lock page, or with flyerbase desk locks."}}
}
