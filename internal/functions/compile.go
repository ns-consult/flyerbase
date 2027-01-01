// Package functions is the Function controller: it runs each Function as a
// Knative Service and writes the namespace's triggers for the dispatcher.
package functions

import (
	"cmp"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/config"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/jobs"
	"github.com/ns-consult/flyerbase/internal/query"
	"github.com/ns-consult/flyerbase/internal/schedule"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/tasks"
	"github.com/ns-consult/flyerbase/internal/topics"
)

var docTypes = map[v1alpha1.DocumentOp]string{
	"created": event.DocumentCreated,
	"updated": event.DocumentUpdated,
	"deleted": event.DocumentDeleted,
	"erased":  event.DocumentErased,
}

var userTypes = map[v1alpha1.UserOp]string{
	"created": event.UserCreated,
	"deleted": event.UserDeleted,
}

var objectTypes = map[v1alpha1.ObjectOp]string{
	"finalized": event.ObjectFinalized,
	"deleted":   event.ObjectDeleted,
}

// Compile turns a trigger of Function name into the stream, subject filter
// and event types the dispatcher consumes.
func Compile(project, env, name string, t *v1alpha1.FunctionTrigger) (*v1alpha1.CompiledTrigger, error) {
	if t == nil {
		return nil, nil
	}
	set := 0
	for _, ok := range []bool{t.Document != nil, t.Storage != nil, t.Schedule != nil, t.Task != nil, t.Config != nil, t.Topic != nil, t.Job != nil, t.User != nil} {
		if ok {
			set++
		}
	}
	if set != 1 {
		return nil, errors.New("set exactly one of document, storage, schedule, task, config, topic, job or user")
	}
	switch {
	case t.User != nil:
		ct := &v1alpha1.CompiledTrigger{Stream: subject.EnvStream(project, env, "AUTH"), Filter: subject.AuthUsers(project, env)}
		for _, op := range t.User.On {
			typ, ok := userTypes[op]
			if !ok {
				return nil, fmt.Errorf("unknown user event %q: use created or deleted", op)
			}
			ct.Types = append(ct.Types, typ)
		}
		if ct.Types == nil {
			ct.Types = []string{event.UserCreated, event.UserDeleted} // the stream has others too
		}
		return ct, nil
	case t.Job != nil:
		if err := jobs.ValidName(t.Job.Name); err != nil {
			return nil, err
		}
		je := jobs.Env{Project: project, Env: env}
		return &v1alpha1.CompiledTrigger{Stream: je.Stream(), Filter: je.Subject(t.Job.Name), Types: []string{event.JobFinished}}, nil
	case t.Topic != nil:
		if err := topics.ValidName(t.Topic.Name); err != nil {
			return nil, err
		}
		te := topics.Env{Project: project, Env: env}
		return &v1alpha1.CompiledTrigger{Stream: te.Stream(), Filter: te.Subject(t.Topic.Name), Types: []string{event.TopicPublished}}, nil
	case t.Config != nil:
		ce := config.Env{Project: project, Env: env}
		filter := ce.Subject("*")
		if t.Config.Set != "" {
			if err := config.ValidSet(t.Config.Set); err != nil {
				return nil, err
			}
			filter = ce.Subject(t.Config.Set)
		}
		return &v1alpha1.CompiledTrigger{Stream: ce.Stream(), Filter: filter, Types: []string{event.ConfigUpdated}}, nil
	case t.Task != nil:
		queue := t.Task.Queue
		if queue == "" {
			queue = name
		}
		if err := tasks.ValidQueue(queue); err != nil {
			return nil, err
		}
		te := tasks.Env{Project: project, Env: env}
		return &v1alpha1.CompiledTrigger{
			Stream: te.Stream(), Filter: te.QueueSubject(queue), Types: []string{event.TaskDispatched},
			Queue: queue,
		}, nil
	case t.Schedule != nil:
		spec := schedule.Spec{Name: TriggerName(name), Cron: t.Schedule.Cron, Every: t.Schedule.Every, TimeZone: t.Schedule.TimeZone}
		if err := spec.Validate(); err != nil {
			return nil, err
		}
		se := schedule.Env{Project: project, Env: env}
		return &v1alpha1.CompiledTrigger{
			Stream: se.Stream(), Filter: se.FiredSubject(spec.Name), Types: []string{event.ScheduleFired},
			Schedule: t.Schedule.DeepCopy(),
		}, nil
	case t.Document != nil:
		db := t.Document.Database
		if db == "" {
			db = "default"
		}
		scope := subject.Scope{Project: project, Env: env, Database: db}
		filter, glob, err := scope.DocumentFilter(t.Document.Path)
		if err != nil {
			return nil, err
		}
		ct := &v1alpha1.CompiledTrigger{Stream: scope.Stream(), Filter: filter, Path: glob}
		for _, op := range t.Document.On {
			typ, ok := docTypes[op]
			if !ok {
				return nil, fmt.Errorf("unknown document operation %q", op)
			}
			ct.Types = append(ct.Types, typ)
		}
		for _, f := range t.Document.Fields {
			if _, err := query.FieldPath(f); err != nil {
				return nil, fmt.Errorf("fields: %w", err)
			}
			ct.Fields = append(ct.Fields, f)
		}
		return ct, nil
	default: // storage
		prefix := strings.Trim(t.Storage.Prefix, "/")
		// Validates the project, env and bucket names.
		probe, err := subject.Object(project, env, t.Storage.Bucket, "x")
		if err != nil {
			return nil, err
		}
		filter := strings.TrimSuffix(probe, ".x")
		if prefix != "" {
			for _, seg := range strings.Split(prefix, "/") {
				if seg == "" || seg == "." || seg == ".." {
					return nil, fmt.Errorf("bad storage prefix %q", t.Storage.Prefix)
				}
				filter += "." + subject.Escape(seg)
			}
		}
		ct := &v1alpha1.CompiledTrigger{Stream: subject.EnvStream(project, env, "STORAGE"), Filter: filter + ".>"}
		for _, op := range t.Storage.On {
			typ, ok := objectTypes[op]
			if !ok {
				return nil, fmt.Errorf("unknown storage event %q: use finalized or deleted", op)
			}
			ct.Types = append(ct.Types, typ)
		}
		if ct.Types == nil {
			// Not everything, as for documents: functions from before there was a
			// choice expect uploads.
			ct.Types = []string{event.ObjectFinalized}
		}
		return ct, nil
	}
}

// TriggerName is the dispatcher trigger of Function name, and the name of
// its schedule.
func TriggerName(name string) string { return "fn-" + name }

// DefaultMaxTimeout is the longest timeout of a Function on a cluster whose
// operator hasn't set another: Knative's own default maximum.
const DefaultMaxTimeout = 10 * time.Minute

// knativeTimeout is what a revision gets that doesn't ask for a timeout.
const knativeTimeout = 5 * time.Minute

// CheckTimeout refuses a Function's timeout that isn't one, is over most, or
// says something else than its delivery.timeout.
func CheckTimeout(spec v1alpha1.FunctionSpec, most time.Duration) error {
	if spec.Timeout == nil {
		return nil
	}
	t := spec.Timeout.Duration
	switch d := spec.Delivery.Timeout; {
	case t <= 0:
		return fmt.Errorf("timeout %s: it has to be longer than nothing", t)
	case t > most:
		return fmt.Errorf("timeout %s is over this cluster's maximum of %s", t, most)
	case d != nil && d.Duration != t:
		return fmt.Errorf("timeout is %s and delivery.timeout is %s: a function has one, so leave out delivery.timeout", t, d.Duration)
	}
	return nil
}

// revisionTimeout is the timeout in seconds that a Function's revision has to
// ask for, or 0 where Knative's own is enough. A delivery.timeout that is over
// the maximum was always taken, so it isn't refused now: the revision gets the
// maximum.
func revisionTimeout(spec v1alpha1.FunctionSpec, most time.Duration) (int64, error) {
	most = cmp.Or(most, DefaultMaxTimeout)
	if err := CheckTimeout(spec, most); err != nil {
		return 0, err
	}
	var t time.Duration
	if spec.Timeout != nil {
		t = spec.Timeout.Duration
	} else if d := spec.Delivery.Timeout; d != nil && d.Duration > knativeTimeout {
		t = min(d.Duration, most)
	}
	return min(int64((t+time.Second-1)/time.Second), int64(most/time.Second)), nil
}

// ParseRate reads a Delivery rateLimit such as 5/s, 30/m or 100/h as
// deliveries per second. Empty is 0, no limit.
func ParseRate(s string) (float64, error) {
	if s == "" {
		return 0, nil
	}
	n, unit, ok := strings.Cut(s, "/")
	per := map[string]float64{"s": 1, "m": 60, "h": 3600}[unit]
	v, err := strconv.ParseFloat(n, 64)
	if !ok || per == 0 || err != nil || v <= 0 {
		return 0, fmt.Errorf("rate limit %q: use a count per s, m or h, such as 5/s", s)
	}
	return v / per, nil
}
