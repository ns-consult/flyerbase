package rules

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cedar-policy/cedar-go/types"
)

func plan(t *testing.T, subject string, ctx map[string]any) Plan {
	t.Helper()
	e := engine(t)
	p, err := e.Plan(context.Background(), PlanRequest{Subject: ref(subject), Action: "list", ResourceType: "Post", Context: ctx})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func ids(rs []Residual) string {
	var out []string
	for _, r := range rs {
		out = append(out, r.PolicyID)
	}
	return strings.Join(out, ",")
}

func TestPlanGuestGetsPublishedFilter(t *testing.T) {
	p := plan(t, "Guest::anonymous", map[string]any{"limit": 20})
	if p.Outcome != PlanConditional || ids(p.Permits) != "list-published" || len(p.Forbids) != 0 {
		t.Fatalf("%+v", p)
	}
	if !strings.Contains(p.Permits[0].Cedar, "resource.published") || strings.Contains(p.Permits[0].Cedar, " is ") {
		t.Fatalf("residual should be just the published test: %s", p.Permits[0].Cedar)
	}
}

func TestPlanOwnerGetsOwnerOrPublished(t *testing.T) {
	p := plan(t, "User::alice", map[string]any{"limit": 20})
	if p.Outcome != PlanConditional || ids(p.Permits) != "list-published,owner-only" {
		t.Fatalf("%+v", p)
	}
}

func TestPlanAdminSeesEverything(t *testing.T) {
	p := plan(t, "User::carol", map[string]any{"limit": 20})
	if p.Outcome != PlanAllowAll || p.AllowedBy[0] != "role-admin" {
		t.Fatalf("%+v", p)
	}
}

func TestPlanPageCapDeniesQuery(t *testing.T) {
	p := plan(t, "User::carol", map[string]any{"limit": 500})
	if p.Outcome != PlanDenyAll {
		t.Fatalf("%+v", p)
	}
}

func TestPlanWrongType(t *testing.T) {
	e := engine(t)
	if _, err := e.Plan(context.Background(), PlanRequest{Subject: ref("User::alice"), Action: "list", ResourceType: "StorageObject"}); !IsBadInput(err) {
		t.Fatal(err)
	}
}

func filterJSON(t *testing.T, r Residual) string {
	t.Helper()
	if r.Filter == nil {
		t.Fatalf("%s: untranslatable: %s", r.PolicyID, r.Untranslatable)
	}
	b, _ := json.Marshal(r.Filter)
	return string(b)
}

func TestPlanFilters(t *testing.T) {
	p := plan(t, "User::alice", map[string]any{"limit": 20})
	got := map[string]string{}
	for _, r := range p.Permits {
		got[r.PolicyID] = filterJSON(t, r)
	}
	want := map[string]string{
		"list-published": `{"field":"published","op":"==","value":true}`,
		"owner-only":     `{"field":"owner","op":"==","value":"alice"}`,
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: %s, want %s", k, got[k], v)
		}
	}

	e := engine(t)
	get, err := e.Plan(context.Background(), PlanRequest{Subject: ref("User::alice"), Action: "get", ResourceType: "Post"})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range get.Permits {
		switch r.PolicyID {
		case "shared-with":
			if s := filterJSON(t, r); s != `{"and":[{"field":"readers","op":"array-contains","value":"alice"},{"not":{"field":"sharedUntil","op":"has"}}]}` {
				t.Errorf("shared-with: %s", s)
			}
		case "public-read":
			if s := filterJSON(t, r); s != `{"and":[{"field":"visibility","op":"==","value":"public"},{"field":"published","op":"==","value":true}]}` {
				t.Errorf("public-read: %s", s)
			}
		case "time-boxed-share":
			if r.Filter != nil || !strings.Contains(r.Untranslatable, "datetime") {
				t.Errorf("datetime comparison should not translate: %+v", r)
			}
		}
	}

	task, err := e.Plan(context.Background(), PlanRequest{Subject: ref("User::alice"), Action: "get", ResourceType: "Task"})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range task.Permits {
		switch r.PolicyID {
		case "task-project-editors":
			if r.Filter != nil || !strings.Contains(r.Untranslatable, "cross-document") {
				t.Errorf("cross-document lookup should not translate: %+v", r)
			}
		case "task-assignee":
			if s := filterJSON(t, r); s != `{"and":[{"field":"assignee","op":"has"},{"field":"assignee","op":"==","value":"alice"}]}` {
				t.Errorf("task-assignee: %s", s)
			}
		}
	}
}

func TestPlanOverHTTP(t *testing.T) {
	srv := httptest.NewServer(Handler(engine(t)))
	defer srv.Close()
	p, err := (&Client{BaseURL: srv.URL}).Plan(context.Background(), PlanRequest{Subject: ref("User::alice"), Action: "list", ResourceType: "Post", Context: map[string]any{"limit": 20}})
	if err != nil {
		t.Fatal(err)
	}
	if p.Outcome != PlanConditional || len(p.Permits) != 2 || p.Permits[0].Filter == nil {
		t.Fatalf("%+v", p)
	}
}

// What the context names is loaded for a plan too, and what the caller doesn't
// know yet never turns into a filter, not even where a policy denies it.
func TestPlanLooksUpWhatContextNames(t *testing.T) {
	const schema = `entity Collection;
entity User;
entity Ban in [Collection] = { "until"?: String };
entity Post in [Collection] = { "open"?: Bool };
action list appliesTo { principal: [User], resource: [Post], context: { "now": datetime, "lookups"?: { "r0"?: Ban } } };
`
	const there = `(context has lookups && context.lookups has r0 && context.lookups.r0 in Collection::"bans")`
	for _, tc := range []struct {
		name, policy string
		ann, ben     PlanOutcome // ben has a ban
		unknown      bool        // whether a filter can come of it if the ban isn't known
	}{
		{"there", `permit (principal, action, resource) when { ` + there + ` };`, PlanDenyAll, PlanAllowAll, false},
		{"not there", `permit (principal, action, resource) when { !` + there + ` };`, PlanAllowAll, PlanDenyAll, false},
		{"a default", `permit (principal, action, resource) when { context has lookups && context.lookups has r0 && (if context.lookups.r0 has until then context.lookups.r0.until else "no") == "no" };`, PlanAllowAll, PlanDenyAll, false},
		{"forbidden", `permit (principal, action, resource); @id("bans") forbid (principal, action, resource) when { ` + there + ` };`, PlanAllowAll, PlanDenyAll, false},
		{"something else", `permit (principal, action, resource) when { resource has open && resource.open };`, PlanConditional, PlanConditional, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, text := range map[string]string{"schema.cedarschema": schema, "policies.cedar": tc.policy} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			rs, err := LoadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			e := New(rs)
			e.Loader = MapLoader{types.NewEntityUID("Ban", "ben"): {
				Attrs: map[string]any{"until": "may"}, Parents: []types.EntityUID{types.NewEntityUID("Collection", "bans")},
			}}
			srv := httptest.NewServer(Handler(e))
			defer srv.Close()
			c := &Client{BaseURL: srv.URL}
			for who, want := range map[string]PlanOutcome{"ann": tc.ann, "ben": tc.ben} {
				r := PlanRequest{Subject: Ref{Type: "User", ID: who}, Action: "list", ResourceType: "Post",
					Context: map[string]any{"lookups": map[string]any{"r0": who}}}
				p, err := c.Plan(t.Context(), r)
				if err != nil {
					t.Fatal(err)
				}
				if p.Outcome != want {
					t.Errorf("the plan for %s is %s, want %s: %+v", who, p.Outcome, want, p)
				}
			}
			p, err := c.Plan(t.Context(), PlanRequest{Subject: Ref{Type: "User", ID: "ann"}, Action: "list", ResourceType: "Post", Unknown: []Unknown{{Name: "lookups.r0"}}})
			if err != nil {
				t.Fatal(err)
			}
			if p.Outcome != PlanConditional {
				t.Fatalf("the plan with an unknown ban is %+v, want conditions", p)
			}
			for _, r := range append(p.Permits, p.Forbids...) {
				if (r.Filter != nil) != tc.unknown {
					t.Errorf("a filter for what isn't known: %+v", r)
				}
			}
		})
	}
}
