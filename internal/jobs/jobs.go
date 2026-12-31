// Package jobs is work that runs to its end, for one project env (issue
// #1233), the counterpart of a Cloud Run job. The Data API keeps each run in a
// key-value bucket and never talks to the cluster. The dispatcher has the
// cluster run it (Runner), writes down how it goes, and publishes an event when
// it has ended.
package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/subject"
)

const (
	// Retention is how long a run can be read after its last change, and so how
	// long its id stands for it. No run takes longer than MaxTimeout.
	Retention = 30 * 24 * time.Hour
	// MaxData is the largest data of a run in bytes: the container gets it as
	// an environment variable.
	MaxData = 32 << 10
	// eventRetention is how long the end of a run can be read in the stream.
	eventRetention = 7 * 24 * time.Hour
)

// State is where a run is.
type State string

// The states of a run. All but the first two are final.
const (
	Pending   State = "pending"
	Running   State = "running"
	Succeeded State = "succeeded"
	Failed    State = "failed"
	TimedOut  State = "timedOut"
	Canceled  State = "canceled"
)

// Final reports whether a run in this state has ended.
func (s State) Final() bool { return s != Pending && s != Running }

// Run is one run of a job.
type Run struct {
	Job   string `json:"job"`
	ID    string `json:"id"`
	State State  `json:"state"`
	// Reason says why it ended as it did, or what it waits for.
	Reason string `json:"reason,omitempty"`
	// CancelRequested says that it is being stopped, or was.
	CancelRequested bool       `json:"cancelRequested,omitempty"`
	CreatedAt       time.Time  `json:"createdAt"`
	StartedAt       *time.Time `json:"startedAt,omitempty"`
	EndedAt         *time.Time `json:"endedAt,omitempty"`
}

// record is a Run as it is kept.
type record struct {
	Run
	Data json.RawMessage `json:"data,omitempty"`
	// Placed says that the cluster has been given the run.
	Placed bool `json:"placed,omitempty"`
	// EndEvent is the id of the event of its end, so that one published twice
	// is one.
	EndEvent string `json:"endEvent"`
	// Origin is who started it.
	Origin event.Origin `json:"origin"`

	revision uint64
}

var (
	namePattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,48}[a-z0-9])?$`)
	idPattern   = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
)

// ErrInvalid is a request that can't be done as it is, and ErrNotFound a run
// that isn't there.
var (
	ErrInvalid  = errors.New("invalid run")
	ErrNotFound = errors.New("no such run")
)

// ValidName checks a job's name.
func ValidName(name string) error {
	if !namePattern.MatchString(name) {
		return fmt.Errorf("%w: job name %q: use 1 to 50 small letters, digits and dashes, no dash at an end", ErrInvalid, name)
	}
	return nil
}

func validID(id string) error {
	if !idPattern.MatchString(id) {
		return fmt.Errorf("%w: run id %q: use 1 to 128 letters, digits, - and _", ErrInvalid, id)
	}
	return nil
}

// Env is one project env's runs.
type Env struct {
	JS           jetstream.JetStream
	Project, Env string
	Replicas     int
}

// Stream has the ends of runs, and Subject those of one job.
func (e Env) Stream() string { return subject.EnvStream(e.Project, e.Env, "JOBS") }

// Subject is where the ends of a job's runs are; a trigger filters on it.
func (e Env) Subject(job string) string { return subject.Job(e.Project, e.Env, job) }

// Bucket keeps the runs.
func (e Env) Bucket() string { return subject.EnvStream(e.Project, e.Env, "RUNS") }

// Ensure creates or updates the stream and the bucket.
func (e Env) Ensure(ctx context.Context) error {
	if _, err := e.JS.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
		Name: e.Stream(), Subjects: []string{e.Subject("*")}, Storage: jetstream.FileStorage,
		Replicas: max(e.Replicas, 1), MaxAge: eventRetention,
	}); err != nil {
		return err
	}
	_, err := e.JS.CreateOrUpdateKeyValue(ctx, jetstream.KeyValueConfig{
		Bucket: e.Bucket(), History: 1, TTL: Retention, Replicas: max(e.Replicas, 1), Description: "Runs of jobs",
	})
	return err
}

func (e Env) kv(ctx context.Context) (jetstream.KeyValue, error) {
	return e.JS.KeyValue(ctx, e.Bucket())
}

func key(job, id string) string { return job + "." + id }

// Start starts a run of a job with data, which is JSON or nothing. A second
// call with the same id gives the run that is there, and false. Without an id
// it gets one.
func (e Env) Start(ctx context.Context, job, id string, data json.RawMessage, o event.Origin) (Run, bool, error) {
	if id == "" {
		id = event.NewID()
	}
	if err := errors.Join(ValidName(job), validID(id)); err != nil {
		return Run{}, false, err
	}
	if len(data) > MaxData {
		return Run{}, false, fmt.Errorf("%w: data has %d bytes, and at most %d are taken: put more into a document or a file", ErrInvalid, len(data), MaxData)
	}
	r := record{Run: Run{Job: job, ID: id, State: Pending, CreatedAt: time.Now().UTC()}, Data: data, EndEvent: event.NewID(), Origin: o}
	kv, err := e.kv(ctx)
	if err != nil {
		return Run{}, false, err
	}
	b, err := json.Marshal(r)
	if err != nil {
		return Run{}, false, err
	}
	if _, err := kv.Create(ctx, key(job, id), b); err != nil {
		if errors.Is(err, jetstream.ErrKeyExists) {
			was, err := e.Get(ctx, job, id)
			return was, false, err
		}
		return Run{}, false, err
	}
	return r.Run, true, nil
}

// Get reads a run.
func (e Env) Get(ctx context.Context, job, id string) (Run, error) {
	if err := errors.Join(ValidName(job), validID(id)); err != nil {
		return Run{}, err
	}
	kv, err := e.kv(ctx)
	if err != nil {
		return Run{}, err
	}
	r, err := read(ctx, kv, key(job, id))
	return r.Run, err
}

// Cancel asks for a run to be stopped. It is canceled once its container has
// ended. One that has ended before stays as it is.
func (e Env) Cancel(ctx context.Context, job, id string) (Run, error) {
	if err := errors.Join(ValidName(job), validID(id)); err != nil {
		return Run{}, err
	}
	kv, err := e.kv(ctx)
	if err != nil {
		return Run{}, err
	}
	for {
		r, err := read(ctx, kv, key(job, id))
		if err != nil || r.State.Final() || r.CancelRequested {
			return r.Run, err
		}
		r.CancelRequested = true
		if err := write(ctx, kv, &r); !errors.Is(err, errChanged) {
			return r.Run, err
		}
	}
}

func read(ctx context.Context, kv jetstream.KeyValue, key string) (record, error) {
	en, err := kv.Get(ctx, key)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return record{}, ErrNotFound
	} else if err != nil {
		return record{}, err
	}
	return parse(en)
}

func parse(en jetstream.KeyValueEntry) (record, error) {
	var r record
	if err := json.Unmarshal(en.Value(), &r); err != nil {
		return r, fmt.Errorf("run %s: %w", en.Key(), err)
	}
	r.revision = en.Revision()
	return r, nil
}

// errChanged says that somebody else wrote the run first: read it again.
var errChanged = errors.New("the run has changed")

func write(ctx context.Context, kv jetstream.KeyValue, r *record) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	rev, err := kv.Update(ctx, key(r.Job, r.ID), b, r.revision)
	var api *jetstream.APIError
	if errors.Is(err, jetstream.ErrKeyExists) || errors.As(err, &api) && api.ErrorCode == jetstream.JSErrCodeStreamWrongLastSequence {
		return errChanged
	}
	if err == nil {
		r.revision = rev
	}
	return err
}

// Finished is the data of a job.v1.finished event.
type Finished struct {
	Job       string     `json:"job"`
	Run       string     `json:"run"`
	State     State      `json:"state"`
	Reason    string     `json:"reason,omitempty"`
	CreatedAt time.Time  `json:"createdAt"`
	StartedAt *time.Time `json:"startedAt,omitempty"`
	EndedAt   time.Time  `json:"endedAt"`
}

// publishEnd says that a run has ended. It can be called again with the same
// run: the event has the same id.
func (e Env) publishEnd(ctx context.Context, r record) error {
	ev, err := event.New(event.JobFinished, "jobs/"+r.Job+"/runs/"+r.ID, r.Origin, Finished{Job: r.Job, Run: r.ID, State: r.State,
		Reason: r.Reason, CreatedAt: r.CreatedAt, StartedAt: r.StartedAt, EndedAt: *r.EndedAt})
	if err != nil {
		return err
	}
	ev.ID, ev.CorrelationID = r.EndEvent, strings.Replace(ev.CorrelationID, ev.ID, r.EndEvent, 1)
	ev.Time = *r.EndedAt
	body, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	msg := nats.NewMsg(e.Subject(r.Job))
	msg.Data = body
	msg.Header.Set(nats.MsgIdHdr, ev.ID)
	_, err = e.JS.PublishMsg(ctx, msg)
	return err
}
