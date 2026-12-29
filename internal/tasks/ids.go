package tasks

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/nats-io/nuid"

	"github.com/ns-consult/flyerbase/internal/subject"
)

// A task that was given an id has a mark in a stream of its own, one subject
// per id: that the id is taken while the task is waiting, planned or in
// progress, and for DedupeWindow after it finished. Whoever finishes the task,
// the dispatcher or Look.Delete, says so in the mark, which then expires.
//
// The mark is made before the task, so it can be there without one: whoever
// made it died in between, or the task was lost. While it is younger than the
// tasks stream's own duplicate window, that window decides. Later the task is
// looked for, and if it is gone the id is free.

// markHeader is on a task that has a mark, with the mark's Key.
const markHeader = "Flyerbase-Task-Mark"

// mark is what the ids stream has for an id.
type mark struct {
	// Key ties a mark to its task, so that a late word about an old task
	// doesn't finish a new one with the same id.
	Key string `json:"key"`
	// Claimed is when the id was taken, before the task was published.
	Claimed time.Time `json:"claimed"`
	// Seq is the task's message in the queue, if known.
	Seq uint64 `json:"seq,omitempty"`
	// Due is when the task was planned for, if it was.
	Due      time.Time `json:"due,omitzero"`
	Finished bool      `json:"finished,omitempty"`

	rev uint64 // the message that holds it
}

// IDStream is the name of the stream of taken ids.
func (e Env) IDStream() string { return subject.EnvStream(e.Project, e.Env, "TASKIDS") }

func (e Env) idPrefix() string { return fmt.Sprintf("%s.%s.%s.taskid", subject.Root, e.Project, e.Env) }

func (e Env) idSubject(queue, id string) string {
	return e.idPrefix() + "." + queue + "." + subject.Escape(id)
}

// IDStreamConfig is the stream of taken ids: the last word on each.
func (e Env) IDStreamConfig() jetstream.StreamConfig {
	return jetstream.StreamConfig{
		Name:              e.IDStream(),
		Subjects:          []string{e.idPrefix() + ".>"},
		Storage:           jetstream.FileStorage,
		Replicas:          max(e.Replicas, 1),
		MaxMsgsPerSubject: 1,
		AllowMsgTTL:       true,
	}
}

func (e Env) window() time.Duration { return cmp.Or(e.dedupe, DedupeWindow) }

// errMoved says that somebody else wrote the mark meanwhile.
var errMoved = errors.New("tasks: the id's mark has changed")

func (e Env) readMark(ctx context.Context, queue, id string) (*mark, error) {
	m, err := e.message(ctx, e.IDStream(), map[string]any{"last_by_subj": e.idSubject(queue, id)})
	if errors.Is(err, jetstream.ErrMsgNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out := &mark{rev: m.Sequence}
	if err := json.Unmarshal(m.Data, out); err != nil {
		return nil, fmt.Errorf("mark of task %q: %w", id, err)
	}
	return out, nil
}

// writeMark replaces the mark that k was read from, or makes the first one.
func (e Env) writeMark(ctx context.Context, queue, id string, k *mark) error {
	body, err := json.Marshal(k)
	if err != nil {
		return err
	}
	opts := []jetstream.PublishOpt{jetstream.WithExpectLastSequencePerSubject(k.rev)}
	if k.Finished {
		opts = append(opts, jetstream.WithMsgTTL(max(e.window(), time.Second)))
	}
	ack, err := e.JS.Publish(ctx, e.idSubject(queue, id), body, opts...)
	var api *jetstream.APIError
	if errors.As(err, &api) && (api.ErrorCode == jetstream.JSErrCodeStreamWrongLastSequence || api.ErrorCode == errCodeSubjectBusy) {
		return errMoved
	}
	if err != nil {
		return err
	}
	k.rev = ack.Sequence
	return nil
}

// errCodeSubjectBusy: another write to the subject is on its way.
const errCodeSubjectBusy = 10164

// maxMoved is how often to look again when somebody else was faster.
const maxMoved = 20

// Finish says that a task is finished: from now on its id stays taken for
// DedupeWindow. header and event are the task's message. A task that wasn't
// given an id has nothing to say.
func (e Env) Finish(ctx context.Context, queue string, header nats.Header, event []byte) error {
	return e.finish(ctx, queue, idOf(&jetstream.RawStreamMsg{Header: header, Data: event}), header.Get(markHeader))
}

func (e Env) finish(ctx context.Context, queue, id, key string) error {
	if key == "" {
		return nil
	}
	for range maxMoved {
		k, err := e.readMark(ctx, queue, id)
		if err != nil || k == nil || k.Key != key || k.Finished {
			return err
		}
		k.Finished = true
		if err := e.writeMark(ctx, queue, id, k); !errors.Is(err, errMoved) {
			return err
		}
		if err := wait(ctx, 5*time.Millisecond); err != nil {
			return err
		}
	}
	return errMoved
}

// enqueueOnce publishes m unless the id is taken. due is zero for a task that
// doesn't wait.
func (e Env) enqueueOnce(ctx context.Context, queue, id string, m *nats.Msg, due time.Time) (Enqueued, error) {
	out := Enqueued{ID: id, At: due}
	// Most ids are new, so the first try doesn't look.
	k := &mark{Key: nuid.Next(), Claimed: time.Now().UTC(), Due: due}
	err := e.writeMark(ctx, queue, id, k)
	for try := 0; errors.Is(err, errMoved); try++ {
		if try == maxMoved {
			return Enqueued{}, err
		}
		if try > 0 {
			if err := wait(ctx, 5*time.Millisecond); err != nil {
				return Enqueued{}, err
			}
		}
		old, rerr := e.readMark(ctx, queue, id)
		switch {
		case rerr != nil:
			return Enqueued{}, rerr
		case old == nil: // it expired, or isn't there yet
			k.rev, k.Claimed = 0, time.Now().UTC()
			err = e.writeMark(ctx, queue, id, k)
			continue
		case old.Finished:
			return Enqueued{ID: id, Duplicate: true}, nil
		}
		// The tasks stream itself still knows a task of a young mark. The rest
		// of the window is left for clocks that differ.
		young := time.Since(old.Claimed) < e.window()*9/10
		task, ferr := e.pending(ctx, queue, id, old, !young)
		if ferr != nil {
			return Enqueued{}, ferr
		}
		if task != nil {
			return pendingTask(id, old, task), nil
		}
		if young {
			k, err = old, nil
			break
		}
		if now, rerr := e.readMark(ctx, queue, id); rerr != nil {
			return Enqueued{}, rerr
		} else if now == nil || now.rev != old.rev {
			continue // it finished while its task was looked for
		}
		// The task is gone, and nobody said that it finished.
		k = &mark{Key: old.Key, Claimed: time.Now().UTC(), Due: due, rev: old.rev}
		err = e.writeMark(ctx, queue, id, k)
	}
	if errors.Is(err, jetstream.ErrNoStreamResponse) {
		if _, serr := e.JS.Stream(ctx, e.IDStream()); errors.Is(serr, jetstream.ErrStreamNotFound) {
			// Streams that an older version made: the tasks stream's duplicate
			// window is all there is until Ensure runs.
			ack, err := e.JS.PublishMsg(ctx, m)
			if err != nil {
				return Enqueued{}, err
			}
			out.Duplicate = ack.Duplicate
			return out, nil
		}
	}
	if err != nil {
		return Enqueued{}, err
	}

	m.Header.Set(markHeader, k.Key)
	ack, err := e.JS.PublishMsg(ctx, m)
	if err != nil {
		return Enqueued{}, err
	}
	if !ack.Duplicate || k.Seq == 0 {
		// Without this the task is only harder to find.
		k.Seq = ack.Sequence
		if !ack.Duplicate {
			k.Due = due
		}
		_ = e.writeMark(ctx, queue, id, k)
	}
	if !ack.Duplicate {
		return out, nil
	}
	// Somebody else's came first, in the last moment.
	task, err := e.pending(ctx, queue, id, k, true)
	if err != nil {
		return Enqueued{}, err
	}
	if task == nil {
		return Enqueued{ID: id, Duplicate: true}, nil
	}
	return pendingTask(id, k, task), nil
}

func pendingTask(id string, k *mark, m *jetstream.RawStreamMsg) Enqueued {
	out := Enqueued{ID: id, Duplicate: true, Pending: true, At: dueAt(m)}
	if out.At.IsZero() && m.Header.Get("Nats-Scheduler") != "" {
		out.At = k.Due
	}
	return out
}

// pending finds a task by its mark, or returns nil. Without search it only
// looks where the task was put, and one that was planned and came due since
// isn't there.
func (e Env) pending(ctx context.Context, queue, id string, k *mark, search bool) (*jetstream.RawStreamMsg, error) {
	plan := e.planned(queue) + "." + subject.Escape(id)
	for _, q := range []map[string]any{{"seq": k.Seq}, {"last_by_subj": plan}} {
		if q["seq"] == uint64(0) {
			continue
		}
		m, err := e.message(ctx, e.Stream(), q)
		if err == nil && idOf(m) == id && (m.Subject == plan || m.Subject == e.QueueSubject(queue)) {
			return m, nil
		}
		if err != nil && !errors.Is(err, jetstream.ErrMsgNotFound) {
			return nil, err
		}
	}
	if !search {
		return nil, nil
	}
	look, err := e.Look(ctx)
	if err != nil {
		return nil, err
	}
	last := look.stream.CachedInfo().State.LastSeq
	// It got into the queue when it was due or, if not planned, was enqueued.
	from := k.Due
	if from.IsZero() {
		from = k.Claimed
	}
	first := last + 1
	m, err := e.message(ctx, e.Stream(), map[string]any{"next_by_subj": e.QueueSubject(queue), "start_time": from.Add(-5 * time.Second)})
	if err == nil {
		first = m.Sequence
	} else if !errors.Is(err, jetstream.ErrMsgNotFound) {
		return nil, err
	}
	for _, part := range [][2]uint64{{first, last}, {1, first - 1}} {
		m, err := look.withID(ctx, e.QueueSubject(queue), id, part[0], part[1])
		if err != nil {
			return nil, err
		}
		if m != nil {
			if k.Seq != m.Sequence { // so that the next one doesn't have to search
				k.Seq = m.Sequence
				_ = e.writeMark(ctx, queue, id, k)
			}
			return m, nil
		}
	}
	return nil, nil
}

// withID returns a message with a task's id, or nil.
func (l *Look) withID(ctx context.Context, subj, id string, first, last uint64) (*jetstream.RawStreamMsg, error) {
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	found := make(chan *jetstream.RawStreamMsg, 1)
	err := l.all(sctx, subj, first, last, func(m *jetstream.RawStreamMsg) {
		if idOf(m) == id {
			select {
			case found <- m:
			default:
			}
			cancel()
		}
	})
	select {
	case m := <-found:
		return m, nil
	default:
		return nil, err
	}
}

// message asks a stream's leader for a message.
func (e Env) message(ctx context.Context, stream string, q map[string]any) (*jetstream.RawStreamMsg, error) {
	req, err := json.Marshal(q)
	if err != nil {
		return nil, err
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
	}
	prefix := strings.TrimSuffix(cmp.Or(e.JS.Options().APIPrefix, jetstream.DefaultAPIPrefix), ".")
	res, err := e.JS.Conn().RequestWithContext(ctx, prefix+".STREAM.MSG.GET."+stream, req)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Message struct {
			Subject string    `json:"subject"`
			Seq     uint64    `json:"seq"`
			Header  []byte    `json:"hdrs"`
			Data    []byte    `json:"data"`
			Time    time.Time `json:"time"`
		} `json:"message"`
		Error *jetstream.APIError `json:"error"`
	}
	if err := json.Unmarshal(res.Data, &resp); err != nil {
		return nil, err
	}
	switch {
	case resp.Error == nil:
	case resp.Error.ErrorCode == jetstream.JSErrCodeMessageNotFound:
		return nil, jetstream.ErrMsgNotFound
	case resp.Error.ErrorCode == jetstream.JSErrCodeStreamNotFound:
		return nil, jetstream.ErrStreamNotFound
	default:
		return nil, resp.Error
	}
	m := &jetstream.RawStreamMsg{Subject: resp.Message.Subject, Sequence: resp.Message.Seq, Data: resp.Message.Data, Time: resp.Message.Time}
	if len(resp.Message.Header) > 0 {
		if m.Header, err = nats.DecodeHeadersMsg(resp.Message.Header); err != nil {
			return nil, err
		}
	}
	return m, nil
}
