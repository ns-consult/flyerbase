package dispatch_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/dispatch"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/functions"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// A function on a path that no subject filter can say gets the documents that
// fit and no others, from the Function's trigger to the delivery.
func TestTriggerOnAPathPattern(t *testing.T) {
	written := []string{"users/anna", "users/bob", "users/anna/comments/c1", "comments/c2", "posts/p/comments/c3", "posts/p/comments/c3/votes/v", "posts/last"}
	patterns := map[string][]string{
		"users/{uid=a*}":            {"users/anna"},
		"{path=**}/comments/{id}":   {"comments/c2", "posts/p/comments/c3", "users/anna/comments/c1"},
		"users/{uid}/{rest=**}":     {"users/anna/comments/c1"},
		"posts/{id=last}":           {"posts/last"},
		"posts/{p}/comments/{c=x*}": nil,
	}
	for _, shards := range []int{1, 4} {
		t.Run(fmt.Sprintf("%d shards", shards), func(t *testing.T) {
			ctx := context.Background()
			_, js := testenv.NATS(t)
			scope := subject.Scope{Project: "demo", Env: "dev", Database: "default"}
			write := func(path string) error {
				_, err := (&commitlog.Log{JS: js, Scope: scope}).Append(ctx, path, commitlog.Any, created(path))
				return err
			}
			if shards > 1 {
				logs, err := commitlog.NewSharded(js, scope, shards, 0, 0)
				if err != nil {
					t.Fatal(err)
				}
				if err := logs.Ensure(ctx, 1); err != nil {
					t.Fatal(err)
				}
				write = func(path string) error {
					_, err := logs.Append(ctx, path, commitlog.Any, created(path))
					return err
				}
			} else if err := (&commitlog.Log{JS: js, Scope: scope}).Ensure(ctx, 1); err != nil {
				t.Fatal(err)
			}

			var mu sync.Mutex
			got := map[string][]string{}
			srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				mu.Lock()
				defer mu.Unlock()
				name := r.Header.Get("Flyerbase-Trigger")
				got[name] = append(got[name], strings.TrimPrefix(r.Header.Get("Ce-Subject"), "documents/"))
			}))
			t.Cleanup(srv.Close)

			names := map[string]string{}
			var files []dispatch.FileTrigger
			for _, p := range append(slices.Collect(maps.Keys(patterns)), "{all=**}") {
				fn := &v1alpha1.Function{}
				fn.Name = fmt.Sprintf("f%d", len(files))
				ct, err := functions.Compile("demo", "dev", fn.Name, &v1alpha1.FunctionTrigger{Document: &v1alpha1.DocumentTrigger{Path: p}})
				if err != nil {
					t.Fatal(err)
				}
				fn.Status = v1alpha1.FunctionStatus{Trigger: ct, URL: srv.URL}
				files = append(files, functions.FileTrigger(fn))
				names[p] = files[len(files)-1].Name
			}
			raw, err := json.Marshal(map[string]any{"triggers": files})
			if err != nil {
				t.Fatal(err)
			}
			ts, err := dispatch.ParseConfig(raw)
			if err != nil {
				t.Fatal(err)
			}
			if ts, err = dispatch.WithShards("demo", "dev", shards, ts); err != nil {
				t.Fatal(err)
			}
			d := &dispatch.Dispatcher{JS: js}
			t.Cleanup(d.Stop)
			if err := d.Apply(ctx, ts); err != nil {
				t.Fatal(err)
			}
			for _, p := range written {
				if err := write(p); err != nil {
					t.Fatal(err)
				}
			}
			// Every event has been looked at once no consumer has one left.
			done := func() bool {
				for s := range js.ListStreams(ctx).Info() {
					st, err := js.Stream(ctx, s.Config.Name)
					if err != nil {
						return false
					}
					for c := range st.ListConsumers(ctx).Info() {
						if c.NumPending+uint64(c.NumAckPending) > 0 {
							return false
						}
					}
				}
				mu.Lock()
				defer mu.Unlock()
				return len(got[names["{all=**}"]]) == len(written)
			}
			for end := time.Now().Add(20 * time.Second); !done(); time.Sleep(50 * time.Millisecond) {
				if time.Now().After(end) {
					t.Fatal("the events aren't all looked at after 20 s")
				}
			}
			mu.Lock()
			defer mu.Unlock()
			for p, want := range patterns {
				g := got[names[p]]
				slices.Sort(g)
				if !slices.Equal(g, want) {
					t.Errorf("%s started for %v, want %v", p, g, want)
				}
			}
		})
	}
}

func created(path string) *event.Event {
	ev, err := event.New(event.DocumentCreated, "documents/"+path, event.Origin{Source: "//test", AuthType: event.AuthUser, AuthID: "alice"}, event.DocumentData{New: map[string]any{"path": path}})
	if err != nil {
		panic(err)
	}
	return ev
}
