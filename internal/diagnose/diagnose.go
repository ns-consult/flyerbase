// Package diagnose finds out where work got stuck: how far the changes of one
// operation got, from the commit log to the functions that listen, and which
// functions are behind. It only reads, and gives nothing of what is in a document,
// nor who wrote it. See docs/observability.md, "Finding out why something is stuck".
package diagnose

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/dispatch"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/subject"
)

const (
	maxSince     = 7 * 24 * time.Hour
	defaultSince = time.Hour
	maxChanges   = 50
	maxScan      = 200_000
	maxWord      = 256
)

// Env is the environment that is looked at.
type Env struct {
	JS     jetstream.JetStream
	Scope  subject.Scope
	Shards int
	// Applied says how much of a shard's log can be read from the database.
	Applied func(ctx context.Context, shard int) (uint64, error)
	Now     func() time.Time // nil: time.Now

	maxScan int // 0: maxScan
}

// Ask names the operation: by its correlation id, or by a document that it changed.
type Ask struct {
	CorrelationID string `json:"correlationId,omitempty" jsonschema:"what all events of one operation share: the correlationid of an event, or its id if nothing caused it"`
	Path          string `json:"path,omitempty" jsonschema:"instead of correlationId: a document that the operation changed, such as orders/o1; its newest change counts"`
	Since         string `json:"since,omitempty" jsonschema:"how far back to look, such as 90m; an hour if empty, at most 168h"`
}

// Function is how far one function is with a change.
type Function struct {
	Name     string `json:"name"`
	State    string `json:"state" jsonschema:"waiting, given, finished, failed, sent again or newer"`
	FailedID string `json:"failedId,omitempty"`
	Reason   string `json:"reason,omitempty"`
	Status   int    `json:"status,omitempty"`
	Attempts int    `json:"attempts,omitempty"`
}

// Change is one change of the operation.
type Change struct {
	EventID    string     `json:"eventId"`
	CausedBy   string     `json:"causedBy,omitempty"`
	Path       string     `json:"path"`
	Version    uint64     `json:"version"`
	Change     string     `json:"change"`
	Time       time.Time  `json:"time"`
	WrittenBy  string     `json:"writtenBy" jsonschema:"what kind of caller wrote it, not who"`
	TraceID    string     `json:"traceId,omitempty"`
	Projection string     `json:"projection" jsonschema:"applied: queries see it. waiting: not yet. unknown: the database gave no answer"`
	Functions  []Function `json:"functions"`
	// LastStage is the last thing that is known to have worked.
	LastStage string `json:"lastStage" jsonschema:"committed, projected or functions finished"`
	Next      string `json:"next" jsonschema:"what to look at next"`
}

// Trace is an operation.
type Trace struct {
	CorrelationID string   `json:"correlationId"`
	Changes       []Change `json:"changes"`
	// Partial says why there may be more changes than these.
	Partial string `json:"partial,omitempty"`
}

// Consumer is a function that listens to events, and how far behind it is.
type Consumer struct {
	Name          string     `json:"name"`
	ListensTo     string     `json:"listensTo"`
	Stalled       bool       `json:"stalled"`
	Waiting       int        `json:"waiting"`
	OldestWaiting *time.Time `json:"oldestWaiting,omitempty"`
	Working       int        `json:"working"`
	Retried       int        `json:"retried"`
	Failed        int        `json:"failed"`
	LastFinished  *time.Time `json:"lastFinished,omitempty"`
	Dispatcher    bool       `json:"dispatcher"`
	Next          string     `json:"next"`
}

var errAsk = errors.New("bad ask")

func bad(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{errAsk}, args...)...)
}

// found is a change in the log.
type found struct {
	ev    *event.Event
	path  string
	shard int
	seq   uint64
}

// Trace follows an operation.
func (e Env) Trace(ctx context.Context, a Ask) (Trace, error) {
	out := Trace{Changes: []Change{}}
	since := defaultSince
	if a.Since != "" {
		var err error
		if since, err = time.ParseDuration(a.Since); err != nil || since <= 0 || since > maxSince {
			return out, bad("since is a time such as 90m, at most %s", maxSince)
		}
	}
	if (a.CorrelationID == "") == (a.Path == "") {
		return out, bad("give correlationId or path, one of them")
	}
	if len(a.CorrelationID) > maxWord {
		return out, bad("correlationId is longer than %d bytes", maxWord)
	}
	logs, err := commitlog.NewSharded(e.JS, e.Scope, max(e.Shards, 1), 0, 0)
	if err != nil {
		return out, err
	}
	begin := e.now().Add(-since)
	out.CorrelationID = a.CorrelationID
	if a.Path != "" {
		log, err := logs.Log(a.Path)
		if err != nil {
			return out, bad("path: %v", err)
		}
		ev, seq, _, err := log.Latest(ctx, a.Path)
		if err != nil {
			return out, err
		}
		if seq == 0 || ev == nil {
			return out, bad("the log has nothing of that document")
		}
		out.CorrelationID = ev.CorrelationID
		// The operation began before this change: look from a bit before it at least.
		if t := ev.Time.Add(-since); t.Before(begin) {
			begin = t
		}
	}
	shards, err := e.Scope.Shards(max(e.Shards, 1))
	if err != nil {
		return out, err
	}
	var all []found
	left := cmp.Or(e.maxScan, maxScan)
	for k, sh := range shards {
		more, err := e.scan(ctx, sh, k, begin, out.CorrelationID, &left, &all)
		if err != nil {
			return out, err
		}
		if more != "" {
			out.Partial = more
		}
	}
	slices.SortStableFunc(all, func(a, b found) int { return a.ev.Time.Compare(b.ev.Time) })
	if len(all) > maxChanges {
		all, out.Partial = all[:maxChanges], fmt.Sprintf("the operation has more than %d changes; these are the first", maxChanges)
	}
	applied := map[int]uint64{}
	var behind map[string]dispatch.Status
	for _, f := range all {
		c := Change{EventID: f.ev.ID, CausedBy: f.ev.CausationID, Path: f.path,
			Version: commitlog.Version{Shard: f.shard, Seq: f.seq}.Encode(len(shards)),
			Change:  f.ev.Type[strings.LastIndex(f.ev.Type, ".")+1:], Time: f.ev.Time.UTC(), WrittenBy: string(f.ev.AuthType),
			TraceID: traceID(f.ev.TraceParent), Projection: "unknown", Functions: []Function{}}
		if _, ok := applied[f.shard]; !ok && e.Applied != nil {
			if n, err := e.Applied(ctx, f.shard); err == nil {
				applied[f.shard] = n
			}
		}
		if n, ok := applied[f.shard]; ok {
			c.Projection = "waiting"
			if n >= f.seq {
				c.Projection = "applied"
			}
		}
		reached, err := dispatch.Reached(ctx, e.JS, e.Scope.Project, e.Scope.Env, shards[f.shard].Stream(), f.seq)
		if err != nil && !errors.Is(err, jetstream.ErrMsgNotFound) {
			return out, err
		}
		for _, r := range reached {
			fn := Function{Name: r.Name, State: r.State}
			if x := r.Failure; x != nil {
				fn.FailedID, fn.Reason, fn.Status, fn.Attempts = x.ID, x.Reason, x.Status, x.Attempts
			}
			c.Functions = append(c.Functions, fn)
			if behind == nil && (r.State == dispatch.ReachWaiting || r.State == dispatch.ReachGiven) {
				if behind, err = e.statuses(ctx); err != nil {
					return out, err
				}
			}
		}
		c.LastStage, c.Next = e.verdict(c, behind)
		out.Changes = append(out.Changes, c)
	}
	return out, nil
}

// scan reads a shard's log from a time on for the changes of an operation. It returns
// why it stopped early, if it did.
func (e Env) scan(ctx context.Context, sh subject.Shard, k int, begin time.Time, correlation string, left *int, all *[]found) (string, error) {
	s, err := e.JS.Stream(ctx, sh.Stream())
	if err != nil {
		return "", err
	}
	info, err := s.Info(ctx)
	if err != nil {
		return "", err
	}
	if info.State.Msgs == 0 || info.State.LastTime.Before(begin) {
		return "", nil
	}
	cons, err := e.JS.OrderedConsumer(ctx, sh.Stream(), jetstream.OrderedConsumerConfig{
		FilterSubjects: []string{sh.Prefix() + ".>"}, DeliverPolicy: jetstream.DeliverByStartTimePolicy, OptStartTime: &begin})
	if err != nil {
		return "", err
	}
	ci, err := cons.Info(ctx)
	if err != nil {
		return "", err
	}
	if ci.NumPending == 0 {
		return "", nil
	}
	it, err := cons.Messages(commitlog.PullAtMost(e.JS, 1000))
	if err != nil {
		return "", err
	}
	defer it.Stop()
	for pending := ci.NumPending; pending > 0; {
		if *left == 0 {
			return "the log has too many changes in that time; give a smaller since", nil
		}
		*left--
		m, err := it.Next(jetstream.NextContext(ctx))
		if err != nil {
			return "", fmt.Errorf("read the log: %w", err)
		}
		md, err := m.Metadata()
		if err != nil {
			return "", err
		}
		if md.Sequence.Stream > info.State.LastSeq {
			return "", nil
		}
		pending = md.NumPending
		// Most changes are of others: don't take them apart.
		if !strings.Contains(string(m.Data()), `"correlationid"`) || subject.IsRestoredMark(m.Subject()) {
			continue
		}
		var ev event.Event
		if event.Unmarshal(m.Data(), &ev) != nil || ev.CorrelationID != correlation {
			continue
		}
		path, ok := strings.CutPrefix(ev.Subject, "documents/")
		if !ok {
			continue
		}
		*all = append(*all, found{ev: &ev, path: path, shard: k, seq: md.Sequence.Stream})
		if len(*all) > maxChanges*4 {
			return fmt.Sprintf("the operation has more than %d changes", maxChanges*4), nil
		}
	}
	return "", nil
}

func traceID(parent string) string {
	if p := strings.Split(parent, "-"); len(p) == 4 {
		return p[1]
	}
	return ""
}

// verdict says what the last stage was that worked, and where to look next. The first
// thing in a change's way comes first.
func (e Env) verdict(c Change, behind map[string]dispatch.Status) (stage, next string) {
	stage = "projected"
	if c.Projection != "applied" {
		stage = "committed"
	}
	rank := []string{dispatch.ReachFailed, dispatch.ReachWaiting, dispatch.ReachGiven, dispatch.ReachResent}
	var worst *Function
	at := len(rank)
	finished := 0
	for i := range c.Functions {
		f := &c.Functions[i]
		if f.State == dispatch.ReachFinished {
			finished++
		}
		if n := slices.Index(rank, f.State); n >= 0 && n < at {
			at, worst = n, f
		}
	}
	switch {
	case worst == nil && c.Projection == "waiting":
		return stage, "the database is behind the log, so queries don't have the change yet: see \"The projection is behind\" in docs/operations.md"
	case worst == nil && c.Projection == "unknown":
		return stage, "the database gave no answer: see \"Postgres lost\" in docs/operations.md, unless it sleeps"
	case worst == nil && finished > 0:
		return "functions finished", "nothing is stuck here; if an effect is missing, read what the functions wrote: flyerbase functions logs NAME"
	case worst == nil:
		return stage, "no function listens to this document since before the change, so nothing more happens by itself"
	case worst.State == dispatch.ReachFailed:
		answer := "gave no answer"
		if worst.Status != 0 {
			answer = fmt.Sprintf("answered %d", worst.Status)
		}
		return stage, fmt.Sprintf("%s was given up on after %d attempts (%s, it %s): read what it wrote around then (flyerbase functions logs %s), then have an operator send it again: flyerbase functions resend %s",
			worst.Name, worst.Attempts, worst.Reason, answer, strings.TrimPrefix(worst.Name, "fn-"), worst.FailedID)
	case worst.State == dispatch.ReachResent:
		return stage, worst.Name + " failed on it and was sent it again; look again in a while"
	}
	st, ok := behind[worst.Name]
	if !ok {
		return stage, worst.Name + " hasn't finished it"
	}
	if worst.State == dispatch.ReachWaiting {
		return stage, fmt.Sprintf("%s hasn't got it yet: %s", worst.Name, e.why(st))
	}
	return stage, fmt.Sprintf("%s has it and isn't done: %s", worst.Name, e.why(st))
}

// why says what holds a function up.
func (e Env) why(st dispatch.Status) string {
	idle := "it never finished an event since NATS started"
	if !st.LastFinished.IsZero() {
		idle = fmt.Sprintf("it last finished one %s ago", max(0, e.now().Sub(st.LastFinished)).Truncate(time.Second))
	}
	switch {
	case !st.Dispatched:
		return "no dispatcher runs for it, so nobody hands it its events: look at the pods of flyerbase-dispatcher and at the Function's status"
	case st.Retried > 0:
		return fmt.Sprintf("%d of the events that it has (%d) failed before and will be tried again (%s): read what it wrote, flyerbase functions logs %s", st.Retried, st.Working, idle, strings.TrimPrefix(st.Name, "fn-"))
	case st.Working >= st.AtOnce && st.AtOnce > 0:
		return fmt.Sprintf("it works on as many events as it may at once, %d (time limit %s, %s): it is slow or hangs", st.Working, st.Timeout, idle)
	case st.Working > 0:
		return fmt.Sprintf("events that it works on: %d (time limit %s, %s)", st.Working, st.Timeout, idle)
	case st.Waiting > 0:
		return fmt.Sprintf("events that wait: %d (%s)", st.Waiting, idle)
	}
	return "nothing holds it up"
}

func (e Env) statuses(ctx context.Context) (map[string]dispatch.Status, error) {
	all, err := dispatch.Statuses(ctx, e.JS, e.Scope.Project, e.Scope.Env)
	if err != nil {
		return nil, err
	}
	out := make(map[string]dispatch.Status, len(all))
	for _, st := range all {
		out[st.Name] = st
	}
	return out, nil
}

// Consumers says how far all functions are that listen to events, the stalled ones
// first. One is stalled if events wait or are tried again, and it finished none for
// longer than its time limit, or if nobody hands it its events.
func (e Env) Consumers(ctx context.Context) ([]Consumer, error) {
	all, err := dispatch.Statuses(ctx, e.JS, e.Scope.Project, e.Scope.Env)
	if err != nil {
		return nil, err
	}
	out := make([]Consumer, len(all))
	for i, st := range all {
		c := Consumer{Name: st.Name, ListensTo: st.ListensTo, Waiting: st.Waiting, OldestWaiting: maybe(st.Oldest), Working: st.Working,
			Retried: st.Retried, Failed: st.Failed, LastFinished: maybe(st.LastFinished), Dispatcher: st.Dispatched, Next: e.why(st)}
		quiet := st.LastFinished.IsZero() || e.now().Sub(st.LastFinished) > st.Timeout
		c.Stalled = !st.Dispatched || quiet && (st.Waiting > 0 || st.Retried > 0)
		if !c.Stalled && st.Failed > 0 {
			c.Next = fmt.Sprintf("it goes on, but was given up on for %d events: flyerbase functions failed -function %s", st.Failed, st.Name)
		}
		out[i] = c
	}
	slices.SortStableFunc(out, func(a, b Consumer) int {
		switch {
		case a.Stalled == b.Stalled:
			return 0
		case a.Stalled:
			return -1
		}
		return 1
	})
	return out, nil
}

func maybe(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	t = t.UTC()
	return &t
}

func (e Env) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}
