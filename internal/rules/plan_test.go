package rules

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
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
