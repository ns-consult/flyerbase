package desk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/query"
)

// The live feed (#364): one document per problem, feeds/{problem}, with
// where each of its tasks stands and its last move, what each of its agents
// does, and when somebody last said something. A screen that listens to it
// through the realtime gateway sees every move as it happens, instead of asking
// desk_status again and again. It is one document rather than one per task
// because who may read a task depends on its problem, and a rule that looks at
// another document can't filter a query, so nobody could listen to a problem's
// tasks together.

// Feed is a problem's live feed.
type Feed struct {
	Problem string              `json:"problem"`
	Tasks   map[string]FeedTask `json:"tasks"`
	// Agents are the problem's agents, by the id that the status feed gives
	// each. It says there when one was last seen: here that would be a change
	// every few minutes for each that waits.
	Agents map[string]FeedAgent `json:"agents,omitempty"`
	// Notes says where the problem's notes stand, if it has any: a screen that
	// shows them reads them anew (Status) when this changes.
	Notes *FeedNotes `json:"notes,omitempty"`
	// Branch is the newest commit of the problem's branch that the checker has
	// read, if it has one: what the next release would bring (Changes) may be
	// another whenever it moves.
	Branch string `json:"branch,omitempty"`
	// Checking is what the checker is on right now, if it is on anything of
	// this problem's: of several checks beside each other, the one that it told of last.
	Checking *Checking `json:"checking,omitempty"`
	// Checks are all that it is on, what it began first coming first.
	Checks []Checking `json:"checks,omitempty"`
}

// FeedTask is where a task stands in the live feed, and its last move.
type FeedTask struct {
	// Title is its name, for a screen that reads nothing but the feed.
	Title string `json:"title,omitempty"`
	// State is where it stands on the map, as in the status feed.
	State string `json:"state"`
	// From is the state it moved from, once the feed has seen it move.
	From string `json:"from,omitempty"`
	// By is who moved it to State, and At when: a new version of the spec
	// that waits for a lock moves it there again. Nothing says who marked a
	// task done or closed it, so then By is empty.
	By *Mover    `json:"by,omitempty"`
	At time.Time `json:"at,omitzero"`
	// Attention are the reasons it needs a person, as in the status feed, each
	// one once, and Turn is TurnWriter while an agent may still come and write
	// its tests.
	Attention []string `json:"attention,omitempty"`
	Turn      string   `json:"turn,omitempty"`
	// Writing is who writes its tests now.
	Writing *Mover `json:"writing,omitempty"`
	// Approved says that the problem's owner approved a release with its work, and
	// Released that one took it to the main branch, where the problem's hand-ins
	// collect on another one first. Held says that none can take an approved one yet.
	Approved bool `json:"approved,omitempty"`
	Held     bool `json:"held,omitempty"`
	Released bool `json:"released,omitempty"`
	// Readings is how many agents have read the change that it is done with, Tried
	// how many of those brought tests that the checker has tried on it by now, and
	// Judged on how many of those a second agent has given its opinion: a screen
	// that shows what they found reads that anew when one of them changes.
	Readings int `json:"readings,omitempty"`
	Tried    int `json:"tried,omitempty"`
	Judged   int `json:"judged,omitempty"`
}

// FeedAgent is an agent in the live feed, with what it does now, as
// AgentStatus has it.
type FeedAgent struct {
	Holder string    `json:"holder"`
	Agent  string    `json:"agent"`
	Seat   string    `json:"seat"`
	Doing  string    `json:"doing,omitempty"`
	Task   string    `json:"task,omitempty"`
	Since  time.Time `json:"since,omitzero"`
	Until  time.Time `json:"until,omitzero"`
}

// FeedNotes is the newest of a problem's notes, and when one of them was last
// written, answered, closed or read.
type FeedNotes struct {
	Newest string    `json:"newest"`
	At     time.Time `json:"at"`
}

// feedNotes says where a problem's notes, newest first, stand.
func feedNotes(ns []Note) *FeedNotes {
	if len(ns) == 0 {
		return nil
	}
	f := &FeedNotes{Newest: ns[0].ID}
	for _, n := range ns {
		f.At = latest(f.At, n.changed())
	}
	return f
}

// Checking is what the checker is on. It names a task, whose state says that
// it waits for the checker already, and never the hand-in.
type Checking struct {
	Task string `json:"task"`
	// For is what it checks for the task: ForCard or ForHandin.
	For string `json:"for"`
	// Step is the run it is on, of Steps: a card takes one of the spec's
	// tests on the branch, and one for each fake. A hand-in's check is one
	// run, and has neither.
	Step  int `json:"step,omitempty"`
	Steps int `json:"steps,omitempty"`
	// Since is when it started, and At when it last got further: one that
	// stands still has stopped, or its run hangs.
	Since time.Time `json:"since"`
	At    time.Time `json:"at"`
}

// ChecksOf is all that the checker is on, by what a live feed, a status or a lock queue has
// as Checking and as Checks: an older checker or desk says the first only.
func ChecksOf(last *Checking, all []Checking) []Checking {
	if len(all) == 0 && last != nil {
		return []Checking{*last}
	}
	return all
}

// What the checker checks for a task.
const (
	ForCard   = "card"    // its newest spec, for the lock card
	ForHandin = "hand-in" // a hand-in on its locked spec
)

// Mover is who moved a task: a person or an agent, with the names and the
// seat the status feed gives a holder, or, with no seat, the checker or the
// problem's rules.
type Mover struct {
	Holder string `json:"holder"`
	Agent  string `json:"agent,omitempty"`
	Seat   string `json:"seat,omitempty"`
}

// The holders that a move names which neither a person nor an agent made.
const (
	MovedByChecker = "checker"
	MovedByRules   = "rules" // the problem's rules locked the task's tests
)

func mover(holder, agent string) *Mover {
	return &Mover{Holder: holder, Agent: agent, Seat: seatOf(holder, agent)}
}

// lastMove is who moved a task to where it stands, and when, from its
// problem's records. The spec is the one locked, or else its newest.
func (ts TaskStatus) lastMove(p problem, task, spec, lock dataapi.Doc, rs []Release, hs []dataapi.Doc, verdicts map[string]verdict) (*Mover, time.Time) {
	var by *Mover
	var at time.Time
	last := func(who *Mover, when time.Time) {
		if !when.Before(at) {
			by, at = who, when
		}
	}
	switch ts.State {
	case StateNoLock:
		// Its newest spec put it there, and a new version puts it there anew:
		// the attacks and the card on the one before count no more.
		if spec.Path != "" {
			return mover(draftedBy(spec)), bornAt(spec)
		}
		// Nobody has drafted one, so the task itself did. Only its owner adds
		// a task without naming a lead, and a yes the parts of an item.
		if a := ts.madeBy; a != nil {
			return mover(a.Holder, a.Agent), ts.created
		}
		lead := str(task.Data, "lead")
		if slices.Contains(p.houseAgents, lead) {
			return mover("agent:"+lead, lead), ts.created
		}
		return mover(p.owner, lead), ts.created
	case StateOpen:
		// Its lock opened it, and whatever ended an attempt since opened it
		// again: a release, the checker's fail on this lock's spec, or a no
		// after a pass. The log's times put them in order, whoever's clock
		// each record was written by.
		if by := str(lock.Data, "by"); by != "" {
			last(mover(by, ""), bornAt(lock))
		} else {
			last(&Mover{Holder: MovedByRules}, bornAt(lock))
		}
		for _, r := range rs {
			last(mover(r.Holder, r.Agent), r.logged)
			if r.Upheld != nil {
				last(r.mover(), r.Upheld.At)
			}
		}
		for _, h := range hs {
			v := verdicts[lastSegment(h.Path)]
			if str(h.Data, "specHash") != ts.SpecHash {
				continue
			}
			if v.outcome != "" {
				last(&Mover{Holder: MovedByChecker}, v.at)
			}
			if v.rejected != nil {
				last(v.rejected.mover(h), v.rejected.At)
			}
		}
	case StateLeased:
		return mover(ts.Holder.Holder, ts.Holder.Agent), ts.Holder.Since
	case StateChecking:
		for _, h := range hs {
			if str(h.Data, "specHash") == ts.SpecHash && verdicts[lastSegment(h.Path)].outcome == "" {
				last(mover(madeBy(h)), bornAt(h))
			}
		}
	case StateVerified:
		return &Mover{Holder: MovedByChecker}, ts.DoneAt
	case StateInParts:
		if s := ts.Split; s != nil { // who said yes to its parts
			return mover(s.Agreed.Holder, s.Agreed.Agent), s.Agreed.At
		}
	case StateMerged, StateClosed:
		if task.UpdateTime != nil {
			at = *task.UpdateTime
		}
	}
	return by, at
}

// next is t once its task stands where ts says.
func (t FeedTask) next(ts TaskStatus) FeedTask {
	n := FeedTask{Title: ts.Title, State: ts.State, From: t.From, By: ts.by, At: ts.at, Approved: ts.Approved != nil, Held: ts.Held != "", Released: ts.Released != nil, Readings: len(ts.read())}
	for _, r := range ts.read() {
		if r.Test != nil && r.Test.Result != "" {
			n.Tried++
		}
		if r.Test != nil && r.Test.Opinion != nil {
			n.Judged++
		}
	}
	n.Attention, n.Turn = ts.Needs()
	if w := ts.Writing; w != nil {
		n.Writing = &Mover{Holder: w.Holder, Agent: w.Agent, Seat: w.Seat}
	}
	switch {
	case t.State != ts.State:
		n.From = t.State
	case ts.State == StateMerged || ts.State == StateClosed:
		// Its document's time, which a new title moves too.
		n.At = t.At
	}
	return n
}

// Track brings a problem's live feed up to date with where its tasks stand,
// what its agents do now and what was said, and writes nothing if none of that
// changed. Whoever moves a task calls it afterwards: the desk through a Tracker,
// and the checker. Two at once can't undo each other: each write names the
// version it read, and the one that loses works the feed out again.
func (d *Desk) Track(ctx context.Context, problemID string) error {
	return d.trackAnd(ctx, problemID, nil)
}

// Checked is Track for the checker once it is through with something that it said it
// was on (Checking), and still is what it is on beside that. The feed stops saying so in
// the write that moves the task, so no screen shows it checked and being checked at once.
func (d *Desk) Checked(ctx context.Context, problemID string, still ...Checking) error {
	return d.trackAnd(ctx, problemID, newChecks(still))
}

// Checking has a problem's live feed say what the checker is on: all of it, with what it
// has something new to tell of at the end. A problem that has no feed yet doesn't get one
// for it: the first move of a task writes it.
func (d *Desk) Checking(ctx context.Context, problemID string, on ...Checking) error {
	w := dataapi.BatchWrite{Op: "update", Path: "feeds/" + problemID, Data: map[string]any{}}
	newChecks(on).in(&w)
	_, err := d.Data.Commit(ctx, w)
	if status(err) == http.StatusNotFound {
		return nil
	}
	return err
}

// checks is what a live feed says that the checker is on.
type checks struct {
	last *Checking
	all  []Checking
}

// newChecks takes all that the checker is on, what it told of last at the end.
func newChecks(on []Checking) *checks {
	if len(on) == 0 {
		return &checks{}
	}
	return &checks{last: &on[len(on)-1], all: slices.SortedStableFunc(slices.Values(on), func(a, b Checking) int { return a.Since.Compare(b.Since) })}
}

// in has an update of a feed say c. What its mask names and its data doesn't have goes.
func (c *checks) in(w *dataapi.BatchWrite) {
	w.UpdateMask = append(w.UpdateMask, "checking", "checks")
	if c.last != nil {
		w.Data["checking"], w.Data["checks"] = c.last, c.all
	}
}

// Feed reads a problem's live feed with the desk's Data credentials: an
// empty one if none is written yet.
func (d *Desk) Feed(ctx context.Context, problemID string) (Feed, error) {
	doc, err := d.Data.Get(ctx, "feeds/"+problemID)
	if status(err) == http.StatusNotFound {
		return Feed{Problem: problemID}, nil
	}
	if err != nil {
		return Feed{}, err
	}
	return feedOf(doc)
}

// trackAnd is Track, and has the feed say what the checker is on, unless on is nil.
func (d *Desk) trackAnd(ctx context.Context, problemID string, on *checks) error {
	var err error
	for range tries {
		if err = d.track(ctx, problemID, on); status(err) != http.StatusConflict {
			return err
		}
	}
	return err
}

func (d *Desk) track(ctx context.Context, problemID string, on *checks) error {
	path := "feeds/" + problemID
	// This read waits for every write committed before it, so that what is
	// read next shows the move that this is called for, and whatever moved
	// before the feed was written last.
	docs, err := d.Data.QueryLatest(ctx, ofProblem("feeds", problemID))
	if err != nil {
		return err
	}
	p, err := d.problem(ctx, problemID)
	if err != nil {
		return err
	}
	b, tasks, there, err := d.standingFor(ctx, Caller{}, p, d.now())
	if err != nil {
		return err
	}
	var was Feed
	i := slices.IndexFunc(docs, func(doc dataapi.Doc) bool { return doc.Path == path })
	if i >= 0 {
		if was, err = feedOf(docs[i]); err != nil {
			return err
		}
	}
	now := make(map[string]FeedTask, len(tasks))
	for _, ts := range tasks {
		now[ts.Task] = was.Tasks[ts.Task].next(ts)
	}
	agents := FeedAgents(there)
	w := dataapi.BatchWrite{Op: "create", Path: path, Data: map[string]any{"tasks": now}}
	if len(agents) > 0 {
		w.Data["agents"] = agents
	}
	notes := feedNotes(b.notes)
	if notes != nil {
		w.Data["notes"] = notes
	}
	var branch string
	if b.branch != nil {
		branch = b.branch.Commit
		w.Data["branch"] = branch
	}
	if i < 0 {
		w.Data["problem"] = problemID
	} else {
		if on != nil && sameJSON(was.Checking, on.last) && sameJSON(was.Checks, on.all) {
			on = nil
		}
		if sameJSON(was.Tasks, now) && sameJSON(was.Agents, agents) && sameJSON(was.Notes, notes) && was.Branch == branch && on == nil {
			return nil
		}
		// What the mask names and the data doesn't have goes.
		w.Op, w.UpdateMask, w.IfVersion = "update", []string{"tasks", "agents", "notes"}, &docs[i].Version
		if was.Branch != branch {
			w.UpdateMask = append(w.UpdateMask, "branch")
		}
		if on != nil {
			on.in(&w)
		}
	}
	_, err = d.Data.Commit(ctx, w)
	return err
}

// FeedAgents are a problem's agents as its live feed has them, or nil if it
// has none.
func FeedAgents(as []AgentStatus) map[string]FeedAgent {
	var out map[string]FeedAgent
	for _, a := range as {
		if out == nil {
			out = map[string]FeedAgent{}
		}
		out[a.ID] = FeedAgent{Holder: a.Holder, Agent: a.Agent, Seat: a.Seat, Doing: a.Doing, Task: a.Task, Since: a.Since, Until: a.Until}
	}
	return out
}

func feedOf(doc dataapi.Doc) (Feed, error) {
	var f Feed
	b, err := json.Marshal(doc.Data)
	if err == nil {
		err = json.Unmarshal(b, &f)
	}
	if err != nil {
		return Feed{}, fmt.Errorf("%s: %w", doc.Path, err)
	}
	return f, nil
}

// TrackAll brings every problem's live feed up to date, for what moved a
// task without the desk or the checker, such as its owner closing it, and
// for what a failed Track missed. The desk runs it with its sweep.
func (d *Desk) TrackAll(ctx context.Context) error {
	docs, err := d.Data.Query(ctx, query.Query{Collection: "problems"})
	if err != nil {
		return err
	}
	var errs []error
	for _, doc := range docs {
		id := lastSegment(doc.Path)
		if err := d.Track(ctx, id); err != nil {
			errs = append(errs, fmt.Errorf("problem %s: %w", id, err))
		}
	}
	return errors.Join(errs...)
}

// Tracker keeps live feeds up to date in the background, so the desk
// answers without waiting for them. Moves that come while it writes go
// into its next write together. Before it writes one, it locks what the
// problem's rules lock now: a task that was given back may have had a new
// version waiting, and should go out with that. And it takes back what needs no
// new tests any more from whoever still writes them.
type Tracker struct {
	desk *Desk
	mu   sync.Mutex
	due  map[string]bool
	wake chan struct{}
}

// NewTracker follows the moves d makes. Its Run writes the feeds.
func NewTracker(d *Desk) *Tracker {
	t := &Tracker{desk: d, due: map[string]bool{}, wake: make(chan struct{}, 1)}
	d.Moved = t.Moved
	return t
}

// Moved says a problem's tasks may have moved. It doesn't block.
func (t *Tracker) Moved(problemID string) {
	t.mu.Lock()
	t.due[problemID] = true
	t.mu.Unlock()
	select {
	case t.wake <- struct{}{}:
	default: // it is awake already, and takes this one too
	}
}

// Run writes the live feeds of the problems that moved until ctx ends. A
// feed it can't write is logged, and TrackAll or the problem's next move
// brings it up to date, as LockAll does with a lock it can't write.
func (t *Tracker) Run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.wake:
		}
		t.mu.Lock()
		due := slices.Sorted(maps.Keys(t.due))
		clear(t.due)
		t.mu.Unlock()
		for _, id := range due {
			if _, err := t.desk.LockByRules(ctx, id); err != nil && ctx.Err() == nil {
				slog.WarnContext(ctx, "specs not locked by the problem's rules", "problem", id, "err", err)
			}
			if _, err := t.desk.settle(ctx, id); err != nil && ctx.Err() == nil {
				slog.WarnContext(ctx, "tasks whose tests are written, not taken back", "problem", id, "err", err)
			}
			if err := t.desk.Track(ctx, id); err != nil && ctx.Err() == nil {
				slog.WarnContext(ctx, "live feed not written", "problem", id, "err", err)
			}
		}
	}
}
