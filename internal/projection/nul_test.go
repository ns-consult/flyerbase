package projection

import (
	"context"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
)

// The Data API refuses a NUL, and a path that isn't UTF-8, but a log may hold
// one from before it did. Postgres can't store it, and one such event must not
// stop the projection.
func TestLoggedNULIsProjected(t *testing.T) {
	e := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	ev, err := event.New(event.DocumentCreated, "documents/p/a",
		event.Origin{Source: "//flyerbase/test", AuthType: event.AuthUser, AuthID: "alice"},
		event.DocumentData{
			New:   map[string]any{"s": "a\x00b", "k\x00": 1, "literal": `\u0000`, "at": "2026-01-02T03:04:05Z"},
			Types: map[string]string{"at": "timestamp", "k\x00": "double"},
		})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.log.Append(ctx, "p/a", 0, ev); err != nil {
		t.Fatal(err)
	}
	write(t, e.log, event.DocumentCreated, "p/odd\x00id", 0, map[string]any{"s": "x"})
	write(t, e.log, event.DocumentCreated, "p/not\xffutf8", 0, map[string]any{"s": "x"})
	seq := write(t, e.log, event.DocumentCreated, "p/b", commitlog.Any, map[string]any{"s": "x"})
	if err := e.store.WaitFor(ctx, seq, 10*time.Second); err != nil {
		t.Fatalf("the projection stopped: %v", err)
	}
	d, ok, err := e.store.Get(ctx, "p/a")
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	got := d.Data
	if got["s"] != "a\uFFFDb" || got["k\uFFFD"] != 1.0 || got["literal"] != `\u0000` {
		t.Errorf("projected as %q", got)
	}
	if _, ok, err := e.store.Get(ctx, "p/odd\uFFFDid"); err != nil || !ok {
		t.Errorf("the document with a NUL in its id: %v %v", ok, err)
	}
	if _, ok, err := e.store.Get(ctx, "p/not\uFFFDutf8"); err != nil || !ok {
		t.Errorf("the document whose id isn't UTF-8: %v %v", ok, err)
	}
}
