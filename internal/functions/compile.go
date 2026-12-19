// Package functions is the Function controller: it runs each Function as a
// Knative Service and writes the namespace's triggers for the dispatcher.
package functions

import (
	"errors"
	"fmt"
	"strings"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/schedule"
	"github.com/ns-consult/flyerbase/internal/subject"
)

var docTypes = map[v1alpha1.DocumentOp]string{
	"created": event.DocumentCreated,
	"updated": event.DocumentUpdated,
	"deleted": event.DocumentDeleted,
}

// Compile turns a trigger of Function name into the stream, subject filter
// and event types the dispatcher consumes.
func Compile(project, env, name string, t *v1alpha1.FunctionTrigger) (*v1alpha1.CompiledTrigger, error) {
	if t == nil {
		return nil, nil
	}
	set := 0
	for _, ok := range []bool{t.Document != nil, t.Storage != nil, t.Schedule != nil} {
		if ok {
			set++
		}
	}
	if set != 1 {
		return nil, errors.New("set exactly one of document, storage or schedule")
	}
	switch {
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
		filter, err := scope.DocumentPattern(t.Document.Path)
		if err != nil {
			return nil, err
		}
		ct := &v1alpha1.CompiledTrigger{Stream: scope.Stream(), Filter: filter}
		for _, op := range t.Document.On {
			typ, ok := docTypes[op]
			if !ok {
				return nil, fmt.Errorf("unknown document operation %q", op)
			}
			ct.Types = append(ct.Types, typ)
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
		return &v1alpha1.CompiledTrigger{
			Stream: subject.EnvStream(project, env, "STORAGE"),
			Filter: filter + ".>",
			Types:  []string{event.ObjectFinalized},
		}, nil
	}
}

// TriggerName is the dispatcher trigger of Function name, and the name of
// its schedule.
func TriggerName(name string) string { return "fn-" + name }
