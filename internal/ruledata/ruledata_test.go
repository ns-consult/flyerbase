package ruledata

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/cedar-policy/cedar-go/types"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

var scope = subject.Scope{Project: "acme", Env: "dev", Database: "default"}

func put(t testing.TB, a func(context.Context, string, *event.Event) error, typ, path string, data map[string]any) {
	t.Helper()
	ev, err := event.New(typ, "documents/"+path, event.Origin{Source: "//t", AuthType: event.AuthSystem}, event.DocumentData{New: data})
	if err != nil {
		t.Fatal(err)
	}
	if err := a(t.Context(), path, ev); err != nil {
		t.Fatal(err)
	}
}

func setup(t testing.TB) (Loader, func(context.Context, string, *event.Event) error) {
	t.Helper()
	_, js := testenv.NATS(t)
	l := &commitlog.Log{JS: js, Scope: scope}
	if err := l.Ensure(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	return Loader{Log: l, Collections: map[string]string{"Post": "posts", "Project": "projects", "Task": "tasks"}},
		func(ctx context.Context, path string, ev *event.Event) error {
			_, err := l.Append(ctx, path, commitlog.Any, ev)
			return err
		}
}

func TestLoad(t *testing.T) {
	one, putOne := setup(t)
	_, js := testenv.NATS(t)
	sh, err := commitlog.NewSharded(js, scope, 4, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := sh.Ensure(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	putSharded := func(ctx context.Context, path string, ev *event.Event) error {
		_, err := sh.Append(ctx, path, commitlog.Any, ev)
		return err
	}
	for name, c := range map[string]struct {
		l   Loader
		put func(context.Context, string, *event.Event) error
	}{"one log": {one, putOne}, "sharded": {Loader{Shards: sh, Collections: one.Collections}, putSharded}} {
		t.Run(name, func(t *testing.T) {
			get := func(typ, id string) *rules.Loaded {
				t.Helper()
				got, err := c.l.Load(t.Context(), types.NewEntityUID(types.EntityType(typ), types.String(id)))
				if err != nil {
					t.Fatalf("%s %q: %v", typ, id, err)
				}
				return got
			}
			for i := range 8 { // in several shards
				id := fmt.Sprintf("p %d*", i)
				if get("Post", id) != nil {
					t.Fatal("found before it was written")
				}
				put(t, c.put, event.DocumentCreated, "posts/"+id, map[string]any{"owner": "alice"})
				got := get("Post", id)
				if got == nil || got.Attrs["owner"] != "alice" || got.Parents[0].ID != "posts" {
					t.Fatalf("%+v", got)
				}
				put(t, c.put, event.DocumentUpdated, "posts/"+id, map[string]any{"owner": "bob"})
				if got := get("Post", id); got.Attrs["owner"] != "bob" {
					t.Fatalf("%+v", got)
				}
				put(t, c.put, event.DocumentDeleted, "posts/"+id, nil)
				if get("Post", id) != nil {
					t.Fatal("found after the delete")
				}
			}
			// Another type, and texts that name no document.
			for _, id := range []string{"", "/", "a/b", "a//b", "*", ">", "\xff", "\x00", strings.Repeat("x", 5000)} {
				if get("Post", id) != nil {
					t.Fatalf("%q found", id)
				}
			}
			if get("User", "alice") != nil {
				t.Fatal("a type without a collection was found")
			}
		})
	}
}

// All of a page's documents are decided on what is committed, too.
func TestPageOfDecisions(t *testing.T) {
	l, app := setup(t)
	rs, err := rules.LoadDir("../rules/testdata/ruleset")
	if err != nil {
		t.Fatal(err)
	}
	eng := rules.New(rs)
	eng.Loader = l
	put(t, app, event.DocumentCreated, "projects/p", map[string]any{"owner": "ann", "editors": []any{"bob"}})
	page := make([]rules.Request, 3)
	for i := range page {
		page[i] = rules.Request{Subject: rules.Ref{Type: "User", ID: "bob", Properties: map[string]any{"roles": []any{}, "emailVerified": true}}, Action: "get",
			Resource: rules.Ref{Type: "Task", ID: fmt.Sprint(i), Properties: map[string]any{"project": "p"}}}
	}
	all := func(want bool) {
		t.Helper()
		ds, err := eng.EvaluateAll(t.Context(), page)
		if err != nil {
			t.Fatal(err)
		}
		for i, d := range ds {
			if d.Allow != want {
				t.Fatalf("task %d: allow %v, want %v (%v)", i, d.Allow, want, d.Errors)
			}
		}
	}
	all(true)
	put(t, app, event.DocumentUpdated, "projects/p", map[string]any{"owner": "ann", "editors": []any{}})
	all(false)
}

func TestLoadUnavailable(t *testing.T) {
	l, _ := setup(t)
	gone := scope
	gone.Env = "gone"
	l.Log = &commitlog.Log{JS: l.Log.JS, Scope: gone}
	uid := types.NewEntityUID("Post", "p")
	if got, err := l.Load(t.Context(), uid); got != nil || !errors.Is(err, rules.ErrUnavailable) {
		t.Fatalf("%v %v", got, err)
	}
	l.Log.JS.Conn().Close()
	l.Timeout = 100 * time.Millisecond
	if got, err := l.Load(t.Context(), uid); got != nil || !errors.Is(err, rules.ErrUnavailable) {
		t.Fatalf("closed connection: %v %v", got, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := l.Load(ctx, uid); !errors.Is(err, context.Canceled) {
		t.Fatalf("a caller that left: %v", err)
	}
}

// BenchmarkLoad compares a lookup in the commit log with one in the
// projection, where rules read before.
func BenchmarkLoad(b *testing.B) {
	l, app := setup(b)
	st := &projection.Store{Pool: testenv.Postgres(b)}
	if err := st.Migrate(b.Context()); err != nil {
		b.Fatal(err)
	}
	for i := range 1000 {
		put(b, app, event.DocumentCreated, fmt.Sprintf("projects/p%d", i), map[string]any{"owner": "ann", "editors": []any{"bob"}})
	}
	uid := types.NewEntityUID("Project", "p500")
	b.Run("log", func(b *testing.B) {
		for b.Loop() {
			if got, err := l.Load(b.Context(), uid); err != nil || got == nil {
				b.Fatal(got, err)
			}
		}
	})
	b.Run("projection", func(b *testing.B) {
		for b.Loop() {
			if _, _, err := st.Get(b.Context(), "projects/p500"); err != nil {
				b.Fatal(err)
			}
		}
	})
}
