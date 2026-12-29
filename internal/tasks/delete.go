package tasks

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/subject"
)

// Advisories is where NATS says, among others, that it stops giving a message
// to a consumer. A Look that deletes listens there, if it may.
const Advisories = "$JS.EVENT.ADVISORY."

const (
	// settle is how long to wait for a word of NATS on what was just deleted.
	settle = 500 * time.Millisecond
	// dueSoon is how near its time a planned task may already be on its way
	// into the queue.
	dueSoon = time.Second
)

// deletion takes tasks out of a queue.
type deletion struct {
	*Look
	queue string
	last  uint64 // the stream's last message when it began
	// plans are the subjects of the planned tasks that were there then, with
	// what was in them if that was read in time.
	plans map[string][][sha256.Size]byte

	mu    sync.Mutex
	taken map[uint64]Stored
	from  map[string]bool // the plans of taken tasks
	given map[uint64]bool // what NATS said it gave to the function
	soon  bool            // a plan was deleted that was about to come due
}

// Delete takes the tasks with this id out of a queue, wherever they are on
// their way, and returns those that it took out, without what was in them, the
// oldest first. One that its function finished before isn't among them. If it
// fails, those that it returns are gone all the same.
func (l *Look) Delete(ctx context.Context, queue, id string) (Queue, []Stored, error) {
	return l.delete(ctx, queue, &id)
}

// DeleteAll takes all tasks out of a queue that are in it now, as Delete does.
// What is added from now on stays.
func (l *Look) DeleteAll(ctx context.Context, queue string) (Queue, []Stored, error) {
	return l.delete(ctx, queue, nil)
}

func (l *Look) delete(ctx context.Context, queue string, id *string) (q Queue, out []Stored, err error) {
	d := &deletion{Look: l, queue: queue, plans: map[string][][sha256.Size]byte{},
		taken: map[uint64]Stored{}, from: map[string]bool{}, given: map[uint64]bool{}}
	planned := l.env.planned(queue) + ".>"
	if id != nil {
		planned = l.env.planned(queue) + "." + subject.Escape(*id)
	}
	stop, err := d.listen()
	if err != nil {
		return q, nil, err
	}
	defer stop()
	// The count comes first: with a task that is added after it, the queue
	// would still look as if it weren't there.
	q, _, err = l.queue(ctx, queue)
	if err != nil {
		return q, nil, err
	}
	info, err := l.stream.Info(ctx, jetstream.WithSubjectFilter(planned))
	if err != nil {
		return q, nil, err
	}
	d.last = info.State.LastSeq
	for s := range info.State.Subjects {
		d.plans[s] = nil
	}

	var found []message
	keep := func(m *jetstream.RawStreamMsg) {
		if id != nil && idOf(m) != *id {
			return
		}
		sum := sha256.Sum256(m.Data)
		d.mu.Lock()
		defer d.mu.Unlock()
		found = append(found, d.message(m))
		if m.Subject != l.env.QueueSubject(queue) {
			d.plans[m.Subject] = append(d.plans[m.Subject], sum)
		}
	}
	for _, s := range []string{planned, l.env.QueueSubject(queue)} {
		if err := l.all(ctx, s, 1, d.last, keep); err != nil {
			return q, nil, err
		}
	}
	err = d.delete(ctx, &q, found)
	if err == nil && len(d.plans) > 0 {
		err = d.cameDue(ctx, &q)
	}
	for _, seq := range d.order() {
		out = append(out, d.taken[seq])
	}
	return q, out, err
}

// message is a task without what is in it: a queue can have more than fits here.
type message struct {
	Stored
	seq  uint64
	plan string // the subject that it is planned on, or was
	mark string // the key of its id's mark, if it has one
}

func (d *deletion) message(m *jetstream.RawStreamMsg) message {
	out := message{d.stored(Queue{Name: d.queue}, m), m.Sequence, m.Header.Get("Nats-Scheduler"), m.Header.Get(markHeader)}
	out.Event = nil
	if out.State == Planned {
		out.plan = m.Subject
	}
	return out
}

func (d *deletion) order() []uint64 {
	var seqs []uint64
	for seq := range d.taken {
		seqs = append(seqs, seq)
	}
	slices.Sort(seqs)
	return seqs
}

// delete takes these messages out, the newest first, so that the function
// doesn't get past one that is gone to another that goes too.
func (d *deletion) delete(ctx context.Context, q *Queue, found []message) error {
	if len(found) == 0 {
		return nil
	}
	before, err := d.taker(ctx, q)
	if err != nil {
		return err
	}
	slices.SortFunc(found, func(a, b message) int { return cmp.Compare(b.seq, a.seq) })
	var unsure []uint64
	err = each(ctx, len(found), func(ctx context.Context, i int) error {
		m := found[i]
		if gone, err := d.remove(ctx, m); err != nil || !gone {
			return err
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		switch {
		case m.State == Planned:
			d.from[m.plan] = true
			d.soon = d.soon || time.Until(m.Due) < dueSoon
		case m.seq <= before:
			m.State = InProgress
		default:
			unsure = append(unsure, m.seq)
		}
		d.taken[m.seq] = m.Stored
		return nil
	})
	if err != nil || len(unsure) == 0 {
		return err
	}
	// The function may have been given some of them just before they went. If it
	// got to a later task since, NATS knows whether it had this one.
	after, err := d.taker(ctx, q)
	if err != nil {
		return err
	}
	unsure = slices.DeleteFunc(unsure, func(seq uint64) bool { return seq > after })
	if len(unsure) == 0 {
		return nil
	}
	if err := wait(ctx, settle); err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, seq := range unsure {
		if d.given[seq] {
			t := d.taken[seq]
			t.State = InProgress
			d.taken[seq] = t
		}
	}
	return nil
}

// cameDue takes out the tasks that were planned at the beginning and came into
// the queue since, as new messages.
func (d *deletion) cameDue(ctx context.Context, q *Queue) error {
	if d.soon {
		if err := wait(ctx, settle); err != nil {
			return err
		}
	}
	info, err := d.stream.Info(ctx)
	if err != nil {
		return err
	}
	var found []message
	err = d.all(ctx, d.env.QueueSubject(d.queue), d.last+1, info.State.LastSeq, func(m *jetstream.RawStreamMsg) {
		t := d.message(m)
		d.mu.Lock()
		defer d.mu.Unlock()
		sums, ours := d.plans[t.plan]
		// The id can have been planned anew, and that one stays.
		if ours && (sums == nil || slices.Contains(sums, sha256.Sum256(m.Data))) {
			found = append(found, t)
		}
	})
	if err != nil {
		return err
	}
	// One whose plan was deleted in the moment in which it came due is a second
	// message of a task that is counted already.
	for _, m := range found {
		if d.from[m.plan] {
			if _, err := d.remove(ctx, m); err != nil {
				return err
			}
		}
	}
	found = slices.DeleteFunc(found, func(m message) bool { return d.from[m.plan] })
	return d.delete(ctx, q, found)
}

// taker looks up which message the queue's function was given last, and keeps
// its name, also if it is removed or comes only now.
func (d *deletion) taker(ctx context.Context, q *Queue) (uint64, error) {
	takers, err := d.takers(ctx)
	if err != nil {
		return 0, err
	}
	t := takers[d.queue]
	if t.name != "" {
		q.Function = t.name
	}
	return t.delivered, nil
}

// remove deletes a message, and says whether it was still there.
func (d *deletion) remove(ctx context.Context, m message) (bool, error) {
	err := d.stream.DeleteMsg(ctx, m.seq)
	if err == nil {
		// If this fails the id is free at once: a mark without a task holds
		// nothing. That is no reason to say that the task wasn't deleted.
		_ = d.env.finish(ctx, d.queue, m.ID, m.mark)
		return true, nil
	}
	// NATS has the same error for all that can go wrong with it.
	if _, look := d.stream.GetMsg(ctx, m.seq); errors.Is(look, jetstream.ErrMsgNotFound) {
		return false, nil
	}
	return false, err
}

// listen hears of each message that goes while the function has it. Without
// the permission to it, one that the function got in the last moment may count
// as waiting.
func (d *deletion) listen() (stop func(), err error) {
	sub, err := d.env.JS.Conn().Subscribe(Advisories+"CONSUMER.MSG_TERMINATED."+d.env.Stream()+".*", func(m *nats.Msg) {
		var e struct {
			Seq uint64 `json:"stream_seq"`
		}
		if json.Unmarshal(m.Data, &e) == nil {
			d.mu.Lock()
			defer d.mu.Unlock()
			d.given[e.Seq] = true
		}
	})
	if err != nil {
		return nil, err
	}
	return func() { _ = sub.Unsubscribe() }, nil
}

func wait(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return context.Cause(ctx)
	case <-time.After(d):
		return nil
	}
}
