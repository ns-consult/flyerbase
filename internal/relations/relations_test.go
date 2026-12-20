package relations

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/cedar-policy/cedar-go/types"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/event/eventtest"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

type fixture struct {
	client  *Client
	log     *Log
	applied chan uint64
}

func setup(t *testing.T) fixture {
	t.Helper()
	url := testenv.OpenFGA(t)
	model, err := os.ReadFile("../../deploy/openfga/model.json")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	c, err := CreateStore(ctx, url, "test-"+t.Name(), model)
	if err != nil {
		t.Fatal(err)
	}
	_, js := testenv.NATS(t)
	l := &Log{JS: js, Project: "acme", Env: "dev", Source: "//flyerbase/test"}
	if err := l.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { eventtest.CheckStream(t, js, l.Stream(), nil) })
	f := fixture{client: c, log: l, applied: make(chan uint64, 100)}
	f.startApplier(t, "openfga-applier")
	return f
}

func (f fixture) startApplier(t *testing.T, durable string) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		_ = (&Applier{Log: f.log, Client: f.client, Durable: durable, OnApplied: func(s uint64) { f.applied <- s }}).Run(ctx)
		close(done)
	}()
	t.Cleanup(func() { cancel(); <-done })
}

func (f fixture) waitFor(t *testing.T, seq uint64) {
	t.Helper()
	for {
		select {
		case s := <-f.applied:
			if s >= seq {
				return
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("sequence %d not applied", seq)
		}
	}
}

var admin = event.Origin{AuthType: event.AuthOperator, AuthID: "ops"}

func TestGrantRevokeThroughTheLog(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	// bob is in team platform, which is nested in team eng.
	f.waitFor(t, must(f.log.Write(ctx, admin, []Tuple{{User: "user:bob", Relation: "member", Object: "team:platform"}}, nil)))
	f.waitFor(t, must(f.log.Write(ctx, admin, []Tuple{{User: "team:platform#member", Relation: "member", Object: "team:eng"}}, nil)))

	src := ParentSource{Client: f.client, Edges: []Edge{{From: "User", FGAUser: "user", Relation: "member", FGAType: "team", To: "Team"}}}
	parents, err := src.Parents(ctx, types.NewEntityUID("User", "bob"))
	if err != nil || len(parents) != 2 {
		t.Fatalf("bob should be in platform and, through nesting, eng: %v %v", parents, err)
	}

	// The rules engine sees it: only eng members may read.
	eng := engineWith(t, `permit (principal in Team::"eng", action == Action::"get", resource is Post);`)
	eng.Parents = src
	allowed := func(who string) bool {
		d, err := eng.Evaluate(ctx, rules.Request{Subject: rules.Ref{Type: "User", ID: who, Properties: map[string]any{"roles": []any{}, "emailVerified": true}},
			Action: "get", Resource: rules.Ref{Type: "Post", ID: "p", Properties: map[string]any{"owner": "x", "visibility": "private", "published": false, "readers": []any{}}}})
		if err != nil {
			t.Fatal(err)
		}
		return d.Allow
	}
	if !allowed("bob") || allowed("alice") {
		t.Fatal("team rule not applied")
	}

	f.waitFor(t, must(f.log.Write(ctx, admin, nil, []Tuple{{User: "user:bob", Relation: "member", Object: "team:platform"}})))
	if allowed("bob") {
		t.Fatal("revoked membership still grants access")
	}
}

func TestReplayRebuildsTheSameState(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	_, _ = f.log.Write(ctx, admin, []Tuple{{User: "user:a", Relation: "member", Object: "team:x"}}, nil)
	_, _ = f.log.Write(ctx, admin, []Tuple{{User: "user:b", Relation: "member", Object: "team:x"}}, nil)
	last := must(f.log.Write(ctx, admin, nil, []Tuple{{User: "user:a", Relation: "member", Object: "team:x"}}))
	f.waitFor(t, last)

	// A fresh OpenFGA store fed from sequence 1 ends in the same state.
	model, _ := os.ReadFile("../../deploy/openfga/model.json")
	fresh, err := CreateStore(ctx, f.client.BaseURL, "replay", model)
	if err != nil {
		t.Fatal(err)
	}
	g := fixture{client: fresh, log: f.log, applied: make(chan uint64, 100)}
	g.startApplier(t, "replay")
	g.waitFor(t, last)
	for _, c := range []struct {
		user string
		want bool
	}{{"user:a", false}, {"user:b", true}} {
		got, err := fresh.Check(ctx, Tuple{User: c.user, Relation: "member", Object: "team:x"})
		if err != nil || got != c.want {
			t.Fatalf("%s: %v %v", c.user, got, err)
		}
	}
}

func engineWith(t *testing.T, policy string) *rules.Engine {
	dir := t.TempDir()
	schema, _ := os.ReadFile("../rules/testdata/ruleset/schema.cedarschema")
	_ = os.WriteFile(filepath.Join(dir, "schema.cedarschema"), schema, 0o600)
	_ = os.WriteFile(filepath.Join(dir, "p.cedar"), []byte(policy), 0o600)
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	return rules.New(rs)
}

func must(seq uint64, err error) uint64 {
	if err != nil {
		panic(err)
	}
	return seq
}
