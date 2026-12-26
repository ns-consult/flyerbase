package rules

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func groupsEngine(t *testing.T, schema, policies string) *Engine {
	t.Helper()
	dir := t.TempDir()
	for name, src := range map[string]string{"schema.cedarschema": schema, "p.cedar": policies} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	rs, err := LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	return New(rs)
}

const groupsSchema = `
entity User;
entity Doc = { open: Bool };
action any;
action read in [any];
action write in [any];
action get, list in [read] appliesTo { principal: User, resource: Doc, context: { now: datetime } };
action update in [write] appliesTo { principal: User, resource: Doc, context: { now: datetime } };
action ping appliesTo { principal: User, resource: Doc, context: { now: datetime } };
`

// A policy on a group of actions is about each action in it, for one document
// and for a list.
func TestActionGroups(t *testing.T) {
	const everything = `@id("everything") permit (principal, action, resource);`
	for _, c := range []struct {
		name, policies string
		allowed        []string // of get, list, update and ping
		reason         string   // of what the policy on the group decides
	}{
		{"a forbid on a group", everything + `@id("group") forbid (principal, action in Action::"read", resource);`, []string{"update", "ping"}, "group"},
		{"a forbid on a list with a group", everything + `@id("group") forbid (principal, action in [Action::"ping", Action::"write"], resource);`, []string{"get", "list"}, "group"},
		{"a forbid on a group of groups", everything + `@id("group") forbid (principal, action in Action::"any", resource);`, []string{"ping"}, "group"},
		{"a forbid that asks for the group in a condition", everything + `@id("group") forbid (principal, action, resource) when { action in Action::"read" };`, []string{"update", "ping"}, "group"},
		{"a permit on a group", `@id("group") permit (principal, action in Action::"read", resource);`, []string{"get", "list"}, ""},
		{"a permit on a group of groups", `@id("group") permit (principal, action in Action::"any", resource);`, []string{"get", "list", "update"}, ""},
		{"a permit on one action", `@id("one") permit (principal, action in [Action::"get"], resource);`, []string{"get"}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := groupsEngine(t, groupsSchema, c.policies)
			for _, action := range []string{"get", "list", "update", "ping"} {
				want := slices.Contains(c.allowed, action)
				d, err := e.Evaluate(context.Background(), Request{Subject: Ref{Type: "User", ID: "ann"}, Action: action,
					Resource: Ref{Type: "Doc", ID: "d", Properties: map[string]any{"open": true}}})
				if err != nil {
					t.Fatal(err)
				}
				if d.Allow != want || len(d.Errors) > 0 {
					t.Errorf("%s: %+v, want allow %v", action, d, want)
				}
				if !want && c.reason != "" && !slices.Equal(d.Reasons, []string{c.reason}) {
					t.Errorf("%s is denied by %q, want %q", action, d.Reasons, c.reason)
				}
				p, err := e.Plan(context.Background(), PlanRequest{Subject: Ref{Type: "User", ID: "ann"}, Action: action, ResourceType: "Doc"})
				if err != nil {
					t.Fatal(err)
				}
				if outcome := map[bool]PlanOutcome{true: PlanAllowAll, false: PlanDenyAll}[want]; p.Outcome != outcome {
					t.Errorf("a plan for %s: %+v, want %s", action, p, outcome)
				}
			}
		})
	}
}

// A group that permits only some documents leaves its condition in the plan.
func TestActionGroupPlanKeepsTheCondition(t *testing.T) {
	e := groupsEngine(t, groupsSchema, `@id("open") permit (principal, action in Action::"read", resource) when { resource.open };`)
	p, err := e.Plan(context.Background(), PlanRequest{Subject: Ref{Type: "User", ID: "ann"}, Action: "list", ResourceType: "Doc"})
	if err != nil {
		t.Fatal(err)
	}
	if p.Outcome != PlanConditional || ids(p.Permits) != "open" || p.Permits[0].Filter == nil {
		t.Errorf("%+v, want the condition of the policy", p)
	}
}

// Nobody who asks can say which group an action is in.
func TestActionGroupsAreTheSchemas(t *testing.T) {
	e := groupsEngine(t, groupsSchema, `@id("group") permit (principal, action in Action::"read", resource);`)
	d, err := e.Evaluate(context.Background(), Request{Subject: Ref{Type: "User", ID: "ann"}, Action: "ping",
		Resource: Ref{Type: "Doc", ID: "d", Properties: map[string]any{"open": true}},
		Entities: []Ref{{Type: "Action", ID: "ping", Parents: []Ref{{Type: "Action", ID: "read"}}}}})
	if err == nil && d.Allow {
		t.Errorf("a caller put ping into the group: %+v", d)
	}
}
