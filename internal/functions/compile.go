// Package functions is the Function controller: it runs each Function as a
// Knative Service and writes the namespace's triggers for the dispatcher.
package functions

import (
	"errors"
	"fmt"
	"strings"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/subject"
)

var docTypes = map[v1alpha1.DocumentOp]string{
	"created": event.DocumentCreated,
	"updated": event.DocumentUpdated,
	"deleted": event.DocumentDeleted,
}

// Compile turns a trigger into the stream, subject filter and event types
// the dispatcher consumes.
func Compile(project, env string, t *v1alpha1.FunctionTrigger) (*v1alpha1.CompiledTrigger, error) {
	switch {
	case t == nil:
		return nil, nil
	case t.Document != nil && t.Storage == nil:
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
	case t.Storage != nil && t.Document == nil:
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
	return nil, errors.New("set exactly one of document or storage")
}
