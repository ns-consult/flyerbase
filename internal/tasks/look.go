package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/subject"
)

// State says where a task is.
type State string

const (
	// Waiting is a task in its queue that nobody has been given yet.
	Waiting State = "waiting"
	// InProgress is one that the queue's function was given and has not
	// finished: it is at work on it, or gets it again.
	InProgress State = "inProgress"
	// Planned is one that isn't due yet.
	Planned State = "planned"
)

// Queue is what is in one queue.
type Queue struct {
	Name                         string
	Waiting, InProgress, Planned int
	Oldest                       time.Time // when the oldest waiting one was added, or zero
	NextDue                      time.Time // when the first planned one is due, or zero
	Function                     string    // the trigger that takes its tasks, or ""

	delivered uint64 // the last message that the function was given
}

// Total is how many tasks are in the queue.
func (q Queue) Total() int { return q.Waiting + q.InProgress + q.Planned }

// Stored is a task as it is in the stream.
type Stored struct {
	ID    string
	State State
	Added time.Time
	Due   time.Time // zero unless it is planned
	Event []byte    // as it was stored
}

// Look reads the queues of an environment, and changes nothing but by Delete and
// DeleteAll: it asks for single messages and never makes a consumer, since in a work-queue stream
// whoever consumes takes a task away.
type Look struct {
	env    Env
	stream jetstream.Stream
}

// lookers is how many messages are asked for at the same time.
const lookers = 16

// ErrOtherStream says that the stream with an environment's name is another
// environment's: project a-b with c and a with b-c have the same one.
var ErrOtherStream = errors.New("the stream is another environment's")

// Look looks into the environment's stream. The error is
// jetstream.ErrStreamNotFound if there is none, and ErrOtherStream if the one
// with its name isn't its own.
func (e Env) Look(ctx context.Context) (*Look, error) {
	s, err := e.JS.Stream(ctx, e.Stream())
	if err != nil {
		return nil, err
	}
	if !slices.Contains(s.CachedInfo().Config.Subjects, e.prefix()+".>") {
		return nil, ErrOtherStream
	}
	return &Look{e, s}, nil
}

// planned is the subject under which a queue's planned tasks are.
func (e Env) planned(queue string) string { return e.prefix() + ".delay." + queue }

// Queues returns the queues that have tasks, by name.
func (l *Look) Queues(ctx context.Context) ([]Queue, error) {
	queues, _, last, err := l.count(ctx, l.env.prefix()+".>")
	if err != nil {
		return nil, err
	}
	at := map[string]*Queue{}
	for i := range queues {
		at[queues[i].Name] = &queues[i]
	}
	if err := l.oldest(ctx, queues, last); err != nil {
		return nil, err
	}
	var mu sync.Mutex
	err = l.all(ctx, l.env.prefix()+".delay.>", 1, last, func(m *jetstream.RawStreamMsg) {
		name, _, _ := strings.Cut(strings.TrimPrefix(m.Subject, l.env.prefix()+".delay."), ".")
		due := dueAt(m)
		mu.Lock()
		defer mu.Unlock()
		if q := at[name]; q != nil && !due.IsZero() && (q.NextDue.IsZero() || due.Before(q.NextDue)) {
			q.NextDue = due
		}
	})
	if err != nil {
		return nil, err
	}
	for i := range queues {
		if queues[i].NextDue.IsZero() {
			queues[i].Planned = 0 // they came due since they were counted
		}
	}
	return slices.DeleteFunc(queues, func(q Queue) bool { return q.Total() == 0 }), nil
}

// oldest finds the oldest waiting task of each queue.
func (l *Look) oldest(ctx context.Context, queues []Queue, last uint64) error {
	var old []*Queue
	for i := range queues {
		if queues[i].Waiting > 0 {
			old = append(old, &queues[i])
		}
	}
	return each(ctx, len(old), func(ctx context.Context, i int) error {
		m, err := l.next(ctx, l.env.QueueSubject(old[i].Name), old[i].delivered+1, last)
		if m != nil {
			old[i].Oldest = m.Time
		} else if err == nil {
			old[i].Waiting = 0 // taken since they were counted
		}
		return err
	})
}

// due returns the queues with tasks that are due, by name, without looking at the
// planned ones: there may be very many.
func (l *Look) due(ctx context.Context) ([]Queue, error) {
	queues, _, last, err := l.count(ctx, l.env.prefix()+".q.>")
	if err != nil {
		return nil, err
	}
	return queues, l.oldest(ctx, queues, last)
}

// Tasks returns a queue and its oldest tasks, at most limit of them. The
// queue may have none.
func (l *Look) Tasks(ctx context.Context, queue string, limit int) (Queue, []Stored, error) {
	q, last, err := l.queue(ctx, queue)
	if err != nil {
		return q, nil, err
	}
	// Two lines of tasks, each in the stream's order, become one.
	type line struct {
		subject string
		head    *jetstream.RawStreamMsg
	}
	var lines []*line
	if q.Waiting+q.InProgress > 0 {
		lines = append(lines, &line{subject: l.env.QueueSubject(queue)})
	}
	if q.Planned > 0 {
		lines = append(lines, &line{subject: l.env.planned(queue) + ".>"})
	}
	for _, n := range lines {
		if n.head, err = l.next(ctx, n.subject, 1, last); err != nil {
			return q, nil, err
		}
	}
	var out []Stored
	for {
		var first *line
		for _, n := range lines {
			if n.head != nil && (first == nil || n.head.Sequence < first.head.Sequence) {
				first = n
			}
		}
		if first == nil {
			break
		}
		out = append(out, l.stored(q, first.head))
		if len(out) == limit {
			return q, out, nil
		}
		if first.head, err = l.next(ctx, first.subject, first.head.Sequence+1, last); err != nil {
			return q, nil, err
		}
	}
	// These are all, whatever was counted: some may have gone meanwhile.
	q.Waiting, q.InProgress, q.Planned = 0, 0, 0
	for _, t := range out {
		switch t.State {
		case Waiting:
			q.Waiting++
		case InProgress:
			q.InProgress++
		case Planned:
			q.Planned++
		}
	}
	return q, out, nil
}

// Find returns a queue and its tasks with this id, the oldest first. More
// than one can have it if they weren't added by Enqueue, or before it kept an id
// for as long as its task is there.
func (l *Look) Find(ctx context.Context, queue, id string) (Queue, []Stored, error) {
	q, last, err := l.queue(ctx, queue)
	if err != nil {
		return q, nil, err
	}
	var found []*jetstream.RawStreamMsg
	var mu sync.Mutex
	keep := func(m *jetstream.RawStreamMsg) {
		if idOf(m) == id {
			mu.Lock()
			defer mu.Unlock()
			found = append(found, m)
		}
	}
	if q.Planned > 0 {
		if err := l.all(ctx, l.env.planned(queue)+"."+subject.Escape(id), 1, last, keep); err != nil {
			return q, nil, err
		}
	}
	if q.Waiting+q.InProgress > 0 {
		if err := l.all(ctx, l.env.QueueSubject(queue), 1, last, keep); err != nil {
			return q, nil, err
		}
	}
	slices.SortFunc(found, func(a, b *jetstream.RawStreamMsg) int {
		if a.Sequence < b.Sequence {
			return -1
		}
		return 1
	})
	out := make([]Stored, len(found))
	for i, m := range found {
		out[i] = l.stored(q, m)
	}
	return q, out, nil
}

// queue counts what is in one.
func (l *Look) queue(ctx context.Context, name string) (Queue, uint64, error) {
	found, takers, last, err := l.count(ctx, l.env.planned(name)+".>", l.env.QueueSubject(name))
	if err != nil {
		return Queue{}, 0, err
	}
	if len(found) > 0 {
		return found[0], last, nil
	}
	return Queue{Name: name, Function: takers[name].name}, last, nil
}

// taker is a queue's consumer.
type taker struct {
	name      string
	delivered uint64
	waiting   int
}

// takers are the queues' consumers, by queue.
func (l *Look) takers(ctx context.Context) (map[string]taker, error) {
	out := map[string]taker{}
	list := l.stream.ListConsumers(ctx)
	for c := range list.Info() {
		for _, s := range append(c.Config.FilterSubjects, c.Config.FilterSubject) {
			if queue, ok := strings.CutPrefix(s, l.env.QueueSubject("")); ok {
				out[queue] = taker{c.Name, c.Delivered.Stream, int(c.NumPending)} //nolint:gosec // a count of messages
			}
		}
	}
	return out, list.Err()
}

// count counts the tasks under these subjects, and returns the queues'
// consumers and the last message that the stream had then. What comes later
// plays no part, or a planned task that comes due meanwhile would be there
// twice.
//
// The stream and its consumers can't be asked in one go. If something moved in
// between, a task that just came would look like one that the function has, so
// it asks again, but not for ever: where tasks come all the time, a count that
// is off by those few has to do.
func (l *Look) count(ctx context.Context, filters ...string) ([]Queue, map[string]taker, uint64, error) {
	for try := 1; ; try++ {
		before, err := l.stream.Info(ctx)
		if err != nil {
			return nil, nil, 0, err
		}
		takers, err := l.takers(ctx)
		if err != nil {
			return nil, nil, 0, err
		}
		subjects := map[string]uint64{}
		last, still := before.State.LastSeq, true
		for _, filter := range filters {
			info, err := l.stream.Info(ctx, jetstream.WithSubjectFilter(filter))
			if err != nil {
				return nil, nil, 0, err
			}
			still = still && info.State.LastSeq == before.State.LastSeq && info.State.Msgs == before.State.Msgs
			last = max(last, info.State.LastSeq)
			maps.Copy(subjects, info.State.Subjects)
		}
		if still || try == 5 {
			return l.queues(subjects, takers), takers, last, nil
		}
	}
}

// queues makes queues of how many messages each subject has.
func (l *Look) queues(subjects map[string]uint64, takers map[string]taker) []Queue {
	queues := map[string]*Queue{}
	for s, n := range subjects {
		kind, rest, _ := strings.Cut(strings.TrimPrefix(s, l.env.prefix()+"."), ".")
		name, _, _ := strings.Cut(rest, ".")
		if kind != "q" && kind != "delay" {
			continue
		}
		q := queues[name]
		if q == nil {
			q = &Queue{Name: name, Function: takers[name].name, delivered: takers[name].delivered}
			queues[name] = q
		}
		switch count := int(n); { //nolint:gosec // a count of messages
		case kind == "delay":
			q.Planned += count
		case q.Function == "":
			q.Waiting = count
		default:
			// NATS counts the ones that weren't given yet. It no longer counts
			// one whose last attempt failed, and that is still there.
			q.Waiting = min(count, takers[name].waiting)
			q.InProgress = count - q.Waiting
		}
	}
	out := make([]Queue, 0, len(queues))
	for _, q := range queues {
		out = append(out, *q)
	}
	slices.SortFunc(out, func(a, b Queue) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// next is the first message from seq to last with a subject, or nil.
func (l *Look) next(ctx context.Context, subj string, seq, last uint64) (*jetstream.RawStreamMsg, error) {
	if seq > last {
		return nil, nil
	}
	m, err := l.stream.GetMsg(ctx, seq, jetstream.WithGetMsgSubject(subj))
	if errors.Is(err, jetstream.ErrMsgNotFound) || err == nil && m.Sequence > last {
		return nil, nil
	}
	return m, err
}

// all reads every message with a subject from first to last, some at the same
// time and so in no order.
func (l *Look) all(ctx context.Context, subj string, first, last uint64, f func(*jetstream.RawStreamMsg)) error {
	head, err := l.next(ctx, subj, first, last)
	if head == nil || err != nil {
		return err
	}
	f(head)
	from := head.Sequence + 1
	step := (last-head.Sequence)/lookers + 1
	return each(ctx, lookers, func(ctx context.Context, i int) error {
		seq := from + uint64(i)*step //nolint:gosec // i is less than lookers
		end := min(last, seq+step-1)
		for {
			m, err := l.next(ctx, subj, seq, end)
			if m == nil || err != nil {
				return err
			}
			f(m)
			seq = m.Sequence + 1
		}
	})
}

// each calls f for 0 to n-1, some at the same time, until one fails.
func each(ctx context.Context, n int, f func(ctx context.Context, i int) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var wg sync.WaitGroup
	todo := make(chan int)
	for range min(n, lookers) {
		wg.Go(func() {
			for i := range todo {
				if err := f(ctx, i); err != nil {
					cancel(err)
				}
			}
		})
	}
	for i := range n {
		todo <- i
	}
	close(todo)
	wg.Wait()
	return context.Cause(ctx)
}

func (l *Look) stored(q Queue, m *jetstream.RawStreamMsg) Stored {
	t := Stored{ID: idOf(m), State: Waiting, Added: m.Time, Event: m.Data}
	switch {
	case m.Subject != l.env.QueueSubject(q.Name):
		t.State, t.Due = Planned, dueAt(m)
	case m.Sequence <= q.delivered:
		t.State = InProgress
	}
	return t
}

// idOf is a task's id: its event's, or for a message that is no event the one
// it was sent with.
func idOf(m *jetstream.RawStreamMsg) string {
	var ev struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(m.Data, &ev) == nil && ev.ID != "" {
		return ev.ID
	}
	_, id, _ := strings.Cut(m.Header.Get(nats.MsgIdHdr), "/")
	return id
}

// dueAt is when a planned task is due.
func dueAt(m *jetstream.RawStreamMsg) time.Time {
	at, _ := time.Parse(time.RFC3339, strings.TrimPrefix(m.Header.Get("Nats-Schedule"), "@at "))
	return at
}
