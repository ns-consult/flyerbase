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
// where each of its tasks stands and its last move. A screen that listens
// to it through the realtime gateway sees every move as it happens, instead
// of asking desk_status again and again. It is one document rather than one
// per task because who may read a task depends on its problem, and a rule
// that looks at another document can't filter a query, so nobody could
// listen to a problem's tasks together.

// Feed is a problem's live feed.
type Feed struct {
	Problem string              `json:"problem"`
	Tasks   map[string]FeedTask `json:"tasks"`
}

// FeedTask is where a task stands in the live feed, and its last move.
type FeedTask struct {
	// State is where it stands on the map, as in the status feed.
	State string `json:"state"`
	// From is the state it moved from, once the feed has seen it move.
	From string `json:"from,omitempty"`
	// By is who moved it to State, and At when. Nothing says who marked a
	// task done or closed it, so then By is empty.
	By *Mover    `json:"by,omitempty"`
	At time.Time `json:"at,omitzero"`
	// Attention are the reasons it needs a person, as in the status feed.
	Attention []string `json:"attention,omitempty"`
}

// Mover is who moved a task: a person or an agent, with the names and the
// seat the status feed gives a holder, or the checker, with no seat.
type Mover struct {
	Holder string `json:"holder"`
	Agent  string `json:"agent,omitempty"`
	Seat   string `json:"seat,omitempty"`
}

// MovedByChecker is the holder a move of the checker's names.
const MovedByChecker = "checker"

func mover(holder, agent string) *Mover {
	return &Mover{Holder: holder, Agent: agent, Seat: seatOf(holder, agent)}
}

// lastMove is who moved a task to where it stands, and when, from its
// problem's records.
func (ts TaskStatus) lastMove(p problem, task, lock dataapi.Doc, rs []Release, hs []dataapi.Doc, verdicts map[string]verdict) (*Mover, time.Time) {
	var by *Mover
	var at time.Time
	last := func(who *Mover, when time.Time) {
		if !when.Before(at) {
			by, at = who, when
		}
	}
	switch ts.State {
	case StateNoLock:
		// Only its owner adds a task without naming a lead.
		lead := str(task.Data, "lead")
		if slices.Contains(p.houseAgents, lead) {
			return mover("agent:"+lead, lead), ts.created
		}
		return mover(p.owner, lead), ts.created
	case StateOpen:
		// Its lock opened it, and whatever ended an attempt since opened it
		// again: a release, the checker's fail on this lock's spec, or a
		// person's no after a pass. The log's times put them in order,
		// whoever's clock each record was written by.
		last(mover(str(lock.Data, "by"), ""), bornAt(lock))
		for _, r := range rs {
			last(mover(r.Holder, r.Agent), r.logged)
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
				last(mover(v.rejected.By, ""), v.rejected.At)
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
	case StateMerged, StateClosed:
		if task.UpdateTime != nil {
			at = *task.UpdateTime
		}
	}
	return by, at
}

// next is t once its task stands where ts says.
func (t FeedTask) next(ts TaskStatus) FeedTask {
	n := FeedTask{State: ts.State, From: t.From, By: ts.by, At: ts.at}
	for _, a := range ts.Attention {
		n.Attention = append(n.Attention, a.Reason)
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

// Track brings a problem's live feed up to date with where its tasks stand
// now, and writes nothing if none of them moved. Whoever moves a task
// calls it afterwards: the desk through a Tracker, and the checker. Two at
// once can't undo each other: each write names the version it read, and the
// one that loses works the feed out again.
func (d *Desk) Track(ctx context.Context, problemID string) error {
	var err error
	for range tries {
		if err = d.track(ctx, problemID); status(err) != http.StatusConflict {
			return err
		}
	}
	return err
}

func (d *Desk) track(ctx context.Context, problemID string) error {
	path := "feeds/" + problemID
	// This read waits for every write committed before it, so that what is
	// read next shows the move that this is called for, and whatever moved
	// before the feed was written last.
	docs, err := d.Data.QueryLatest(ctx, query.Query{Collection: "feeds", Where: []query.Filter{{Field: "problem", Op: "==", Value: problemID}}})
	if err != nil {
		return err
	}
	p, err := d.problem(ctx, problemID)
	if err != nil {
		return err
	}
	tasks, err := d.taskStatuses(ctx, Caller{}, p, d.now())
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
	w := dataapi.BatchWrite{Op: "create", Path: path, Data: map[string]any{"problem": problemID, "tasks": now}}
	if i >= 0 {
		if sameJSON(was.Tasks, now) {
			return nil
		}
		w = dataapi.BatchWrite{Op: "update", Path: path, Data: map[string]any{"tasks": now}, UpdateMask: []string{"tasks"},
			IfVersion: &docs[i].Version}
	}
	_, err = d.Data.Commit(ctx, w)
	return err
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
// into its next write together.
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
// brings it up to date.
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
			if err := t.desk.Track(ctx, id); err != nil && ctx.Err() == nil {
				slog.WarnContext(ctx, "live feed not written", "problem", id, "err", err)
			}
		}
	}
}
