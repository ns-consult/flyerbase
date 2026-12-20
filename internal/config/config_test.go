package config

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"testing"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/event/eventtest"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

var origin = event.Origin{Source: "//test", AuthType: event.AuthWorkload, AuthID: "deployer"}

const v1 = `{
  "$schema": "https://flagd.dev/schema/v0/flags.json",
  "flags": {
    "new-checkout": {"state": "ENABLED", "variants": {"on": true, "off": false}, "defaultVariant": "off",
      "targeting": {"if": [{"$ref": "staff"}, "on", "off"]}},
    "banner": {"state": "ENABLED", "variants": {"a": "Hello", "b": "Hi"}, "defaultVariant": "a"}
  },
  "$evaluators": {"staff": {"ends_with": [{"var": "email"}, "@example.com"]}}
}`

// The same flags, keys reordered and reformatted: the same revision.
const v1Reordered = `{"flags":{"banner":{"defaultVariant":"a","variants":{"b":"Hi","a":"Hello"},"state":"ENABLED"},
 "new-checkout":{"targeting":{"if":[{"$ref":"staff"},"on","off"]},"defaultVariant":"off","state":"ENABLED","variants":{"off":false,"on":true}}},
 "$schema":"https://flagd.dev/schema/v0/flags.json","$evaluators":{"staff":{"ends_with":[{"var":"email"},"@example.com"]}}}`

const v2 = `{
  "flags": {
    "new-checkout": {"state": "ENABLED", "variants": {"on": true, "off": false}, "defaultVariant": "on",
      "targeting": {"if": [{"$ref": "staff"}, "on", "off"]}},
    "banner": {"state": "ENABLED", "variants": {"a": "Hello", "b": "Hi"}, "defaultVariant": "a"},
    "dark-mode": {"state": "DISABLED", "variants": {"on": true, "off": false}, "defaultVariant": "off"}
  },
  "$schema": "https://flagd.dev/schema/v0/flags.json",
  "$evaluators": {"staff": {"ends_with": [{"var": "email"}, "@example.com"]}}
}`

func TestParseRejects(t *testing.T) {
	for name, raw := range map[string]string{
		"not json":        `{`,
		"no flags":        `{"flags": {}}`,
		"bad state":       `{"flags": {"a": {"state": "ON", "variants": {"on": true}, "defaultVariant": "on"}}}`,
		"no variants":     `{"flags": {"a": {"state": "ENABLED", "variants": {}}}}`,
		"default missing": `{"flags": {"a": {"state": "ENABLED", "variants": {"on": true}, "defaultVariant": "off"}}}`,
		"unknown field":   `{"flags": {"a": {"state": "ENABLED", "variants": {"on": true}, "defaultVarient": "on"}}}`,
		"bad key":         `{"flags": {"a b": {"state": "ENABLED", "variants": {"on": true}}}}`,
	} {
		if _, err := Parse([]byte(raw)); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestRevisionAndChanged(t *testing.T) {
	a, err := Parse([]byte(v1))
	if err != nil {
		t.Fatal(err)
	}
	b, err := Parse([]byte(v1Reordered))
	if err != nil {
		t.Fatal(err)
	}
	if a.Revision() != b.Revision() {
		t.Fatalf("formatting changed the revision: %s, %s", a.Revision(), b.Revision())
	}
	c, _ := Parse([]byte(v2))
	if got := Changed(a, c); !slices.Equal(got, []string{"dark-mode", "new-checkout"}) {
		t.Fatalf("changed %v", got)
	}
	if got := Changed(nil, a); !slices.Equal(got, []string{"$evaluators", "banner", "new-checkout"}) {
		t.Fatalf("first publish changed %v", got)
	}
}

func setup(t *testing.T) Env {
	t.Helper()
	_, js := testenv.NATS(t)
	e := Env{JS: js, Project: "demo", Env: "dev"}
	if err := e.Ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { eventtest.CheckStream(t, js, e.Stream(), nil) })
	return e
}

func TestPublishHistoryRollback(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	if _, err := e.Current(ctx, "web"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("empty set: %v", err)
	}
	r1, err := e.Publish(ctx, "web", []byte(v1), origin)
	if err != nil || r1 == nil || r1.PreviousRevision != "" {
		t.Fatalf("first publish %+v, %v", r1, err)
	}
	if r1.Event.Type != event.ConfigUpdated || r1.Event.Subject != "config/web" {
		t.Fatalf("event %+v", r1.Event)
	}
	// Publishing the same flags again, however formatted, is a no-op.
	if again, err := e.Publish(ctx, "web", []byte(v1Reordered), origin); err != nil || again != nil {
		t.Fatalf("republish %+v, %v", again, err)
	}
	r2, err := e.Publish(ctx, "web", []byte(v2), origin)
	if err != nil || r2.PreviousRevision != r1.Revision || !slices.Equal(r2.Changed, []string{"dark-mode", "new-checkout"}) {
		t.Fatalf("second publish %+v, %v", r2, err)
	}
	cur, err := e.Current(ctx, "web")
	if err != nil || cur.Revision != r2.Revision || cur.Sequence != r2.Sequence {
		t.Fatalf("current %+v, %v", cur, err)
	}
	var flags FlagSet
	if err := json.Unmarshal(cur.Flags, &flags); err != nil || flags.Flags["new-checkout"].DefaultVariant != "on" {
		t.Fatalf("current flags %s, %v", cur.Flags, err)
	}
	// Another set is independent.
	if _, err := e.Publish(ctx, "mobile", []byte(v1), origin); err != nil {
		t.Fatal(err)
	}

	r3, err := e.Rollback(ctx, "web", r1.Revision, origin)
	if err != nil || r3.Revision != r1.Revision || r3.RolledBackTo != r1.Revision || r3.PreviousRevision != r2.Revision {
		t.Fatalf("rollback %+v, %v", r3, err)
	}
	hist, err := e.History(ctx, "web")
	if err != nil {
		t.Fatal(err)
	}
	var revs []string
	for _, h := range hist {
		revs = append(revs, h.Revision)
	}
	if !slices.Equal(revs, []string{r1.Revision, r2.Revision, r1.Revision}) {
		t.Fatalf("history %v", revs)
	}
	if _, err := e.Rollback(ctx, "web", "nope", origin); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown revision: %v", err)
	}
	if _, err := e.Publish(ctx, "Web!", []byte(v1), origin); err == nil {
		t.Fatal("bad set name accepted")
	}
}

// Of concurrent publishes from the same revision, one wins and the others
// see a conflict instead of overwriting it unseen.
func TestPublishConflict(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	if _, err := e.Publish(ctx, "web", []byte(v1), origin); err != nil {
		t.Fatal(err)
	}
	sets := []string{v2,
		`{"flags": {"x": {"state": "ENABLED", "variants": {"on": true}, "defaultVariant": "on"}}}`,
		`{"flags": {"y": {"state": "ENABLED", "variants": {"on": true}, "defaultVariant": "on"}}}`,
		`{"flags": {"z": {"state": "ENABLED", "variants": {"on": true}, "defaultVariant": "on"}}}`}
	var wg sync.WaitGroup
	var mu sync.Mutex
	wins, conflicts := 0, 0
	for _, s := range sets {
		wg.Go(func() {
			_, err := e.Publish(ctx, "web", []byte(s), origin)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				wins++
			case errors.Is(err, ErrConflict):
				conflicts++
			default:
				t.Error(err)
			}
		})
	}
	wg.Wait()
	hist, err := e.History(ctx, "web")
	if err != nil {
		t.Fatal(err)
	}
	if wins+conflicts != len(sets) || len(hist) != 1+wins {
		t.Fatalf("%d wins, %d conflicts, %d revisions", wins, conflicts, len(hist))
	}
	for i := 1; i < len(hist); i++ {
		if hist[i].PreviousRevision != hist[i-1].Revision {
			t.Fatalf("revision %d skipped its predecessor: %+v", i, hist[i].Updated)
		}
	}
}
