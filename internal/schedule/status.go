package schedule

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/event"
)

// Status is a schedule as NATS has it, and what is known of its firings.
type Status struct {
	Spec
	// LastFired is when the timetable last fired it, as far as the stream
	// still has the event. Starts by hand (Run) don't count. Zero if there
	// is no such event.
	LastFired time.Time
	// Next is when NATS said, on that event, that it is due next. Zero if
	// there is no such event, or if the schedule changed after it.
	Next time.Time
}

// ErrNoSchedule is returned for a name that no schedule has.
var ErrNoSchedule = errors.New("no such schedule")

// List returns the env's schedules, sorted by name. It changes nothing.
func (e Env) List(ctx context.Context) ([]Status, error) {
	stream, err := e.JS.Stream(ctx, e.Stream())
	if err != nil {
		return nil, err
	}
	info, err := stream.Info(ctx, jetstream.WithSubjectFilter(e.defSubject(">")))
	if err != nil {
		return nil, err
	}
	var all []Status
	for subj := range info.State.Subjects {
		def, err := stream.GetLastMsgForSubject(ctx, subj)
		if errors.Is(err, jetstream.ErrMsgNotFound) {
			continue // removed just now
		}
		if err != nil {
			return nil, err
		}
		name := strings.TrimPrefix(subj, e.defSubject(""))
		st := Status{}
		if st.Spec, err = specOf(def.Data); err != nil {
			return nil, fmt.Errorf("schedule %s: %w", name, err)
		}
		st.Name = name
		seq, h, at, err := e.lastFired(ctx, stream, name)
		if err != nil {
			return nil, fmt.Errorf("schedule %s: %w", name, err)
		}
		st.LastFired = at
		if seq > def.Sequence {
			// It has no time if NATS sees no next one.
			st.Next, _ = time.Parse(time.RFC3339Nano, h.Get(headerNext))
		}
		all = append(all, st)
	}
	slices.SortFunc(all, func(a, b Status) int { return strings.Compare(a.Name, b.Name) })
	return all, nil
}

// specOf reads a schedule back from its definition (see definition).
func specOf(def []byte) (Spec, error) {
	var ev struct {
		Data Spec `json:"data"`
	}
	err := json.Unmarshal(def, &ev)
	return ev.Data, err
}

// lastFired finds the newest event that the timetable fired: its sequence,
// headers and time, or a zero sequence if the stream has none. Events of
// starts by hand can be in front of it, any number of them. So it looks
// through the end of the stream first, and then through ever larger parts,
// and an interval of a second with a week of events costs no more than others.
func (e Env) lastFired(ctx context.Context, stream jetstream.Stream, name string) (uint64, nats.Header, time.Time, error) {
	last, err := stream.GetLastMsgForSubject(ctx, e.FiredSubject(name))
	if errors.Is(err, jetstream.ErrMsgNotFound) {
		return 0, nil, time.Time{}, nil
	}
	if err != nil {
		return 0, nil, time.Time{}, err
	}
	if last.Header.Get(headerScheduler) != "" {
		return last.Sequence, last.Header, last.Time, nil
	}
	for before, size := last.Sequence, uint64(256); before > 1; size *= 4 {
		from := uint64(1)
		if before > size {
			from = before - size
		}
		seq, h, at, err := e.newestFired(ctx, stream, name, from, before)
		if seq > 0 || err != nil {
			return seq, h, at, err
		}
		before = from
	}
	return 0, nil, time.Time{}, nil
}

// newestFired is lastFired for the part of the stream from one sequence up
// to, and without, another.
func (e Env) newestFired(ctx context.Context, stream jetstream.Stream, name string, from, before uint64) (seq uint64, h nats.Header, at time.Time, err error) {
	cons, err := stream.CreateConsumer(ctx, jetstream.ConsumerConfig{
		FilterSubject: e.FiredSubject(name), DeliverPolicy: jetstream.DeliverByStartSequencePolicy, OptStartSeq: from,
		AckPolicy: jetstream.AckNonePolicy, HeadersOnly: true, MemoryStorage: true, InactiveThreshold: time.Minute,
	})
	if err != nil {
		return 0, nil, time.Time{}, err
	}
	defer func() { _ = stream.DeleteConsumer(context.WithoutCancel(ctx), cons.CachedInfo().Name) }()
	for pending := cons.CachedInfo().NumPending; pending > 0; {
		batch, err := cons.FetchNoWait(500)
		if err != nil {
			return 0, nil, time.Time{}, err
		}
		got := false
		for m := range batch.Messages() {
			md, err := m.Metadata()
			if err != nil {
				return 0, nil, time.Time{}, err
			}
			if md.Sequence.Stream >= before {
				return seq, h, at, nil
			}
			got, pending = true, md.NumPending
			if m.Headers().Get(headerScheduler) != "" {
				seq, h, at = md.Sequence.Stream, m.Headers(), md.Timestamp
			}
		}
		if err := batch.Error(); err != nil {
			return 0, nil, time.Time{}, err
		}
		if !got {
			break // the rest is no longer kept
		}
	}
	return seq, h, at, nil
}

// Run starts a schedule now and returns the event's id. It publishes the
// event that the timetable would, with an id and a time of its own, to where
// the schedule's trigger listens. The definition stays untouched, so the
// timetable goes on as it was.
func (e Env) Run(ctx context.Context, name string) (string, error) {
	if !namePattern.MatchString(name) {
		return "", fmt.Errorf("%w: %q", ErrNoSchedule, name)
	}
	stream, err := e.JS.Stream(ctx, e.Stream())
	if err != nil {
		return "", err
	}
	def, err := stream.GetLastMsgForSubject(ctx, e.defSubject(name))
	if errors.Is(err, jetstream.ErrMsgNotFound) {
		return "", fmt.Errorf("%w: %q", ErrNoSchedule, name)
	}
	if err != nil {
		return "", err
	}
	id := "schedule-" + name + "-run-" + event.NewID()
	body, err := restamp(def.Data, id, time.Now())
	if err != nil {
		return "", fmt.Errorf("schedule %s: %w", name, err)
	}
	// Without the scheduler's headers it isn't taken for one of the timetable's.
	m := nats.NewMsg(e.FiredSubject(name))
	m.Data = body
	m.Header.Set(nats.MsgIdHdr, id)
	if e.Operator != "" {
		m.Header.Set(OperatorHeader, url.PathEscape(e.Operator)) // a header takes no line breaks
	}
	if _, err := e.JS.PublishMsg(ctx, m, jetstream.WithExpectStream(e.Stream())); err != nil {
		return "", err
	}
	return id, nil
}
