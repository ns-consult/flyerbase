package realtime

import (
	"context"
	"testing"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/ruledata"
)

// A change reaches a listener only if the rules allow it on what is
// committed by then: here bob may see a task as an editor of its project,
// and loses that just before the task changes, while the projection stands
// still.
func TestListenerRulesLookUpWhatIsCommitted(t *testing.T) {
	f := setupStopped(t)
	api := f.gw.API
	api.Types["tasks"] = "Task"
	f.rules.Loader = ruledata.Loader{Log: api.Log, Collections: map[string]string{"Project": "projects"}}
	put := func(typ, path string, data map[string]any) {
		t.Helper()
		ev, err := event.New(typ, "documents/"+path, event.Origin{Source: "//t", AuthType: event.AuthSystem}, event.DocumentData{New: data})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := api.Log.Append(t.Context(), path, commitlog.Any, ev); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = (&projection.Materializer{JS: api.Log.JS, Scope: scope, Store: api.Store, Gen: 1}).Run(ctx)
	}()
	stop := func() { cancel(); <-done }
	t.Cleanup(stop)
	project := func(editors ...any) map[string]any { return map[string]any{"owner": "ann", "editors": editors} }
	put(event.DocumentCreated, "projects/p", project("bob"))
	put(event.DocumentCreated, "tasks/t", map[string]any{"project": "p", "n": 1})
	f.caughtUp(t)
	s := f.listen(t, "bob", "doc=tasks/t", "")
	if ev := s.next(t); ev.kind != "snapshot" {
		t.Fatalf("want a snapshot, got %+v", ev)
	}
	stop()

	put(event.DocumentUpdated, "tasks/t", map[string]any{"project": "p", "n": 2})
	change(t, s.next(t), "modified", "tasks/t")
	put(event.DocumentUpdated, "projects/p", project("carl"))
	put(event.DocumentUpdated, "tasks/t", map[string]any{"project": "p", "n": 3})
	change(t, s.next(t), "removed", "tasks/t")
	put(event.DocumentUpdated, "projects/p", project("bob"))
	put(event.DocumentUpdated, "tasks/t", map[string]any{"project": "p", "n": 4})
	change(t, s.next(t), "added", "tasks/t")
}
