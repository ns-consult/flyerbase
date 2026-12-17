package rules

import (
	"context"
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
