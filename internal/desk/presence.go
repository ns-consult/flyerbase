package desk

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/dataapi"
)

// Where each agent is (#661). A lease says who works on a task, or writes its
// tests. An agent that attacks tests, or that waits for something to do, holds
// none, so the desk notes what each agent last asked it for, in one document
// per agent and problem, and the status feed and the live feed say from that
// where it is. No agent has to tell, and none can say that it is at work when
// it isn't.

// What an agent does now, as far as the desk knows.
const (
	DoingTask      = "working"           // it holds a task's live lease, to make its change
	DoingWrite     = "writing-tests"     // it holds a task's live lease, to write its tests
	DoingAttack    = "attacking"         // it has a task's tests, to attack them
	DoingRead      = "reading"           // it has a task's change that passed, to read it
	DoingJudge     = "judging"           // it has another agent's objection to one, to judge it
	DoingSplit     = "judging-split"     // it has the parts that another agent would make an item in, to judge them
	DoingIdea      = "drafting-idea"     // it has somebody's idea, to write the item that it would make of it
	DoingWaitTask  = "waiting-for-task"  // it keeps asking for a task
	DoingWaitItem  = "waiting-for-item"  // it keeps asking for a task that needs tests
	DoingWaitTests = "waiting-for-tests" // it keeps asking for tests to attack
	DoingWaitWork  = "waiting-for-work"  // it keeps asking for any of these
)

// What an agent last did at the desk.
const (
	DidTakeTask    = "took-task"
	DidHandIn      = "handed-in"
	DidGiveBack    = "gave-back"
	DidLapse       = "lapsed"    // its lease ended, for want of a heartbeat or at its longest
	DidTakeItem    = "took-item" // a task whose tests it writes
	DidPublish     = "published" // a version of a task's tests
	DidTakeTests   = "took-tests"
	DidAttack      = "attacked"
	DidTakeChange  = "took-change" // one that passed, to read it
	DidRead        = "read"
	DidTakeProof   = "took-objection" // to a change, with tests that it fails, to judge them
	DidJudge       = "judged"
	DidTakeSplit   = "took-split" // the parts that an agent would make an item in, to judge them
	DidSplit       = "judged-split"
	DidTakeIdea    = "took-idea" // to write a draft of it
	DidDraft       = "drafted-idea"
	DidFindNoTask  = "found-no-task"
	DidFindNoItem  = "found-no-item"
	DidFindNoTests = "found-no-tests"
	DidFindNoWork  = "found-no-work" // of any kind
	DidLook        = "looked"        // it read the board
)

const (
	// QuietWait is how long after it last asked an agent still counts as
	// waiting: flyerbase desk work, next, write and review ask again within 5
	// minutes.
	QuietWait = 7 * time.Minute
	// QuietAttack is how long an agent counts as attacking the tests it took,
	// or as reading the change, or judging the objection or the item's parts, that it
	// took. It works on its own machine meanwhile, and says nothing until it has
	// recorded its attack, or what it found.
	QuietAttack = time.Hour
	// attackTurn is how long the desk gives nobody else the tests that an agent
	// took to attack, or the change, the objection or the item's parts that it took.
	attackTurn = 30 * time.Minute
	// AgentGone is how long the status feed names an agent that hasn't been
	// back.
	AgentGone = 7 * 24 * time.Hour
	// seenEvery is how much later an agent has to be back for the desk to
	// note that and nothing else.
	seenEvery = time.Minute
	// noteTime is how long an agent waits for the desk to note where it is.
	noteTime = 5 * time.Second
)

// AgentStatus is where one of a problem's agents is: a house agent, or one
// that a person works on the problem with.
type AgentStatus struct {
	// ID is the agent's on this problem, as in the live feed.
	ID     string `json:"id"`
	Holder string `json:"holder"`
	Agent  string `json:"agent"`
	Model  string `json:"model,omitempty"`
	Seat   string `json:"seat"`
	// Doing is what it does now, on Task if that is about one, and since when.
	// Until is when it stops waiting, if it said so. All are left out when the
	// desk knows of nothing that it does.
	Doing string    `json:"doing,omitempty"`
	Task  string    `json:"task,omitempty"`
	Since time.Time `json:"since,omitzero"`
	Until time.Time `json:"until,omitzero"`
	// Last is what it last did at the desk, and Seen when it was last there.
	Last LastVisit `json:"last"`
	Seen time.Time `json:"seen"`
}

// LastVisit is what an agent last did at the desk, for which task if it was
// about one, and when. An agent that asks again and again for what there is
// none of has done so since the first time.
type LastVisit struct {
	Did  string    `json:"did"`
	Task string    `json:"task,omitempty"`
	At   time.Time `json:"at"`
}

// Visit is what an agent did at the desk.
type Visit struct {
	// Did is one of the Did constants. One that only looks has still last done
	// what it did before.
	Did  string
	Task string
	// Spec is the version of the task's tests that it published, took, attacked or
	// judged, and Handin the one whose change it took to read, or read, or that
	// the tests which it judges are against.
	Spec   string
	Handin string
	// Until is until when it goes on asking for what there was none of.
	Until time.Time
}

// same says that it did the same thing as w, about the same.
func (v Visit) same(w Visit) bool {
	return v.Did == w.Did && v.Task == w.Task && v.Spec == w.Spec && v.Handin == w.Handin
}

// presence is what the desk noted of an agent.
type presence struct {
	id, holder, agent, model string
	Visit
	// It did that first at since, and last at at. It may have read the board
	// after that, so seen is when it was last at the desk.
	since, at, seen time.Time
}

func presenceID(problemID, holder, agent string) string {
	return problemID + "-" + lockerID(holder+" "+agent)
}

func presenceOf(doc dataapi.Doc) presence {
	m := doc.Data
	return presence{id: lastSegment(doc.Path), holder: str(m, "holder"), agent: str(m, "agent"), model: str(m, "model"),
		Visit: Visit{Did: str(m, "did"), Task: str(m, "task"), Spec: str(m, "spec"), Handin: str(m, "handin"), Until: timeOf(m, "until")},
		since: timeOf(m, "since"), at: timeOf(m, "at"), seen: timeOf(m, "seen")}
}

// Visited notes what an agent did at the desk, if it works on the problem. A
// person without an agent isn't noted. What the desk can't write is logged:
// the agent has its answer, and its next call writes it anew.
func (d *Desk) Visited(ctx context.Context, c Caller, problemID string, v Visit) {
	if c.Agent == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), noteTime)
	defer cancel()
	if err := d.visited(ctx, c, problemID, v); err != nil {
		slog.WarnContext(ctx, "where an agent is, not noted", "problem", problemID, "agent", c.Agent, "err", err)
	}
}

// gives notes that an agent has something from now on, such as tests to attack, and says
// whether it has. It hasn't if another agent got the same in the meantime, while the board
// was read from which it was chosen: agents that wait all ask again at the moment at which
// there is something new, and each would do the same work. So a desk gives one thing after
// the other, and first looks at what the log says that the others have. Whoever had this
// before since, had something else: an item's parts can be named anew.
func (d *Desk) gives(ctx context.Context, c Caller, problemID string, v Visit, since time.Time) bool {
	d.giving.Lock()
	defer d.giving.Unlock()
	taken, err := d.taken(ctx, c, problemID, v, since)
	if err != nil {
		slog.WarnContext(ctx, "what other agents have, not read", "problem", problemID, "agent", c.Agent, "err", err)
	}
	if taken {
		return false
	}
	d.Visited(ctx, c, problemID, v)
	return true
}

// taken says that another agent has what v is about, by all that the log has now.
func (d *Desk) taken(ctx context.Context, c Caller, problemID string, v Visit, since time.Time) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, noteTime)
	defer cancel()
	p, err := d.problem(ctx, problemID)
	if err != nil {
		return false, err
	}
	docs, err := d.Data.QueryLatest(ctx, ofProblem("presence", problemID))
	if err != nil {
		return false, err
	}
	now, me := d.now(), seat{c.holder(), c.Agent}
	return slices.ContainsFunc(p.there(docs), func(r presence) bool {
		return (seat{r.holder, r.agent}) != me && r.same(v) && r.took(since, now)
	}), nil
}

func (d *Desk) visited(ctx context.Context, c Caller, problemID string, v Visit) error {
	was, err := d.presence(ctx, c, problemID)
	if err != nil {
		return err
	}
	now := d.now()
	is := presence{model: c.Model, Visit: v, since: now, at: now, seen: now}
	switch {
	case was == nil:
		// Anyone's agent may read a public problem's board.
		if _, err := d.member(ctx, c, problemID); err != nil {
			if errors.Is(err, ErrNotAllowed) {
				return nil
			}
			return err
		}
	case v.Did == DidLook:
		is.Visit, is.since, is.at = was.Visit, was.since, was.at
	case v.same(was.Visit) && now.Sub(was.at) <= quiet(v.Did):
		is.since = was.since // it hasn't stopped since
	}
	return d.note(ctx, c, problemID, was, is)
}

// lapsed notes that an agent's lease ended because it was gone, unless it has
// done something else since it took the task.
func (d *Desk) lapsed(ctx context.Context, l Lease) error {
	c := Caller{Agent: l.Agent, Model: l.Model}
	if l.Agent == "" {
		return nil
	}
	if !strings.HasPrefix(l.Holder, "agent:") {
		c.Person = l.Holder
	}
	did := DidTakeTask
	if l.For == ForTests {
		did = DidTakeItem
	}
	was, err := d.presence(ctx, c, l.Problem)
	if err != nil || was == nil || was.Did != did || was.Task != l.Task {
		return err
	}
	is := presence{model: c.Model, Visit: Visit{Did: DidLapse, Task: l.Task}, since: l.ExpiresAt, at: l.ExpiresAt, seen: was.seen}
	if l.beatAt.After(is.seen) {
		is.seen = l.beatAt
	}
	return d.note(ctx, c, l.Problem, was, is)
}

// presence reads what the desk noted of an agent, or nil if it noted nothing.
func (d *Desk) presence(ctx context.Context, c Caller, problemID string) (*presence, error) {
	doc, err := d.Data.Get(ctx, "presence/"+presenceID(problemID, c.holder(), c.Agent))
	if status(err) == http.StatusNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	p := presenceOf(doc)
	return &p, nil
}

// note writes what became of an agent, unless that is only that it was there
// again a moment later.
func (d *Desk) note(ctx context.Context, c Caller, problemID string, was *presence, is presence) error {
	same := was != nil && is.same(was.Visit) && is.model == was.model && is.Until.Equal(was.Until) && is.since.Equal(was.since)
	if same && is.seen.Sub(was.seen) < seenEvery {
		return nil
	}
	data := map[string]any{"did": is.Did, "since": stamp(is.since), "at": stamp(is.at), "seen": stamp(is.seen)}
	for k, s := range map[string]string{"model": is.model, "task": is.Task, "spec": is.Spec, "handin": is.Handin} {
		if s != "" {
			data[k] = s
		}
	}
	if !is.Until.IsZero() {
		data["until"] = stamp(is.Until)
	}
	// What the mask names and the data doesn't have goes.
	w := dataapi.BatchWrite{Op: "update", Path: "presence/" + presenceID(problemID, c.holder(), c.Agent), Data: data,
		UpdateMask: []string{"model", "did", "task", "spec", "handin", "since", "until", "at", "seen"}}
	if was == nil {
		data["problem"], data["holder"], data["agent"] = problemID, c.holder(), c.Agent
		w.Op, w.UpdateMask = "create", nil
	}
	if _, err := d.Data.Commit(ctx, w); err != nil {
		return err
	}
	if !same {
		d.moved(problemID)
	}
	return nil
}

// quiet is how long an agent that did something at the desk still counts as
// being on it, when it hasn't been back for it.
func quiet(did string) time.Duration {
	switch did {
	case DidTakeTests, DidTakeChange, DidTakeProof, DidTakeSplit:
		return QuietAttack
	case DidTakeIdea:
		return ideaTurn
	}
	return QuietWait
}

// doing is what an agent does at now, going by what it last did. A task that
// it works on is its lease's to say.
func (p presence) doing(now time.Time) string {
	if now.Sub(p.at) > quiet(p.Did) {
		return ""
	}
	// It waits if it said so, or if it asked more than once.
	waits := now.Before(p.Until) || p.Until.IsZero() && p.at.After(p.since)
	switch {
	case p.Did == DidTakeTests:
		return DoingAttack
	case p.Did == DidTakeChange:
		return DoingRead
	case p.Did == DidTakeProof:
		return DoingJudge
	case p.Did == DidTakeSplit:
		return DoingSplit
	case p.Did == DidTakeIdea:
		return DoingIdea
	case p.Did == DidFindNoTask && waits:
		return DoingWaitTask
	case p.Did == DidFindNoItem && waits:
		return DoingWaitItem
	case p.Did == DidFindNoTests && waits:
		return DoingWaitTests
	case p.Did == DidFindNoWork && waits:
		return DoingWaitWork
	}
	return ""
}

// having are the agents that have something from the desk at now, by what they do
// with it and the id of what it is: a change's hand-in for one that reads it, an item
// for one that judges its parts, and else a version of a task's tests.
func having(ps []presence, now time.Time, doing string) map[string][]presence {
	out := map[string][]presence{}
	for _, p := range ps {
		if p.doing(now) != doing {
			continue
		}
		of := p.Spec
		switch doing {
		case DoingRead:
			of = p.Handin
		case DoingSplit:
			of = p.Task
		}
		out[of] = append(out[of], p)
	}
	return out
}

// mayAttackNext says that an agent is at work on the problem at now, or waits for some,
// and that what the desk gives it next can be tests to attack. One that only waits for a
// task, or for one that needs tests, takes nothing else.
func (p presence) mayAttackNext(now time.Time) bool {
	switch p.doing(now) {
	case DoingAttack, DoingRead, DoingJudge, DoingSplit, DoingIdea, DoingWaitTests, DoingWaitWork:
		return true
	}
	return false
}

// awaiting are the agents that wait at now for a task of the problem that needs
// tests, or for any kind of work if they may write tests.
func (p problem) awaiting(ps []presence, now time.Time) []seat {
	var out []seat
	for _, a := range ps {
		switch a.doing(now) {
		case DoingWaitItem:
		case DoingWaitWork:
			if p.writes(a.caller()) != nil {
				continue
			}
		default:
			continue
		}
		out = append(out, seat{a.holder, a.agent})
	}
	return out
}

// caller is the agent as someone who asks the desk for something.
func (p presence) caller() Caller {
	c := Caller{Agent: p.agent, Model: p.model}
	if !strings.HasPrefix(p.holder, "agent:") {
		c.Person = p.holder
	}
	return c
}

// presences are what the desk noted of a problem's agents.
func (d *Desk) presences(ctx context.Context, p problem) ([]presence, error) {
	docs, err := d.byProblem(ctx, "presence", p.id)
	return p.there(docs), err
}

// there is what the desk noted of the problem's agents. One that works on it no longer
// isn't among them.
func (p problem) there(docs []dataapi.Doc) []presence {
	var out []presence
	for _, doc := range docs {
		if a := presenceOf(doc); p.works(a.caller()) {
			out = append(out, a)
		}
	}
	return out
}

// agents say where each of a problem's agents is at now, the one that was
// there last first.
func agents(problemID string, ps []presence, tasks []TaskStatus, now time.Time) []AgentStatus {
	byID := map[string]AgentStatus{}
	for _, p := range ps {
		a := AgentStatus{ID: p.id, Holder: p.holder, Agent: p.agent, Model: p.model, Seat: seatOf(p.holder, p.agent),
			Last: LastVisit{Did: p.Did, Task: p.Task, At: p.since}, Seen: p.seen}
		if a.Doing = p.doing(now); a.Doing != "" {
			a.Task, a.Since, a.Until = p.Task, p.since, p.Until
		}
		byID[p.id] = a
	}
	// A lease says more than a visit: its holder keeps it with heartbeats.
	for _, ts := range tasks {
		h, doing, did := ts.Holder, DoingTask, DidTakeTask
		if h == nil {
			h, doing, did = ts.Writing, DoingWrite, DidTakeItem
		}
		if h == nil || h.Agent == "" {
			continue
		}
		id := presenceID(problemID, h.Holder, h.Agent)
		a, ok := byID[id]
		if !ok {
			a = AgentStatus{ID: id, Holder: h.Holder, Agent: h.Agent, Seat: h.Seat, Last: LastVisit{Did: did, Task: ts.Task, At: h.Since}}
		}
		a.Model, a.Doing, a.Task, a.Since, a.Until = h.Model, doing, ts.Task, h.Since, time.Time{}
		if ts.beat.After(a.Seen) {
			a.Seen = ts.beat
		}
		byID[id] = a
	}
	var out []AgentStatus
	for _, a := range byID {
		if a.Doing != "" || now.Sub(a.Seen) < AgentGone {
			out = append(out, a)
		}
	}
	slices.SortFunc(out, func(x, y AgentStatus) int {
		return cmp.Or(y.Seen.Compare(x.Seen), strings.Compare(x.ID, y.ID))
	})
	return out
}
