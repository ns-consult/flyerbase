package v1alpha1

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestLoadSwarm(t *testing.T) {
	f := filepath.Join(t.TempDir(), "swarm.yaml")
	if err := os.WriteFile(f, []byte(`
apiVersion: flyerbase.dev/v1alpha1
kind: Swarm
metadata: { name: triage }
spec:
  members:
    - { agent: flyer-extractor, roles: [extract] }
    - { agent: flyer-checker, roles: [check, extract] }
  board: { collection: boards }
  roles:
    - { name: extract }
    - { name: check, lease: 90s }
  budget: { tokens: 200000, window: 1h }
  maxHops: 6
`), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := LoadSwarm(f)
	if err != nil {
		t.Fatal(err)
	}
	if m, ok := s.Member("flyer-checker"); !ok || len(m.Roles) != 2 {
		t.Fatalf("member %+v %v", m, ok)
	}
	if _, ok := s.Member("someone"); ok {
		t.Fatal("non-member found")
	}
	if s.Lease("check") != 90*time.Second || s.Lease("extract") != DefaultLease {
		t.Fatalf("leases %v %v", s.Lease("check"), s.Lease("extract"))
	}
	if s.BudgetWindow() != time.Hour || (&Swarm{}).BudgetWindow() != DefaultBudgetWindow {
		t.Fatal("budget window")
	}
}

func TestSwarmValidate(t *testing.T) {
	s := Swarm{Metadata: ObjectMeta{Name: "Bad_Name"}, Spec: SwarmSpec{
		Members: []SwarmMember{{Agent: "a", Roles: []string{"ghost"}}, {Agent: "a"}},
		Board:   SwarmBoard{Collection: "a/b"},
		Roles:   []SwarmRole{{Name: "work", Lease: "soon"}, {Name: "work"}, {Name: "idle"}},
		Budget:  SwarmBudget{Tokens: -1, Window: "5s"},
		MaxHops: 99,
	}}
	err := s.Validate()
	if !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	for _, w := range []string{
		"metadata.name", "role \"ghost\" is not in spec.roles", "agent a is listed twice", "board.collection",
		"lease \"soon\"", "role work is declared twice", "no member takes role idle", "budget.tokens", "budget.window", "maxHops",
	} {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("error lacks %q: %v", w, err)
		}
	}
	if err := (&Swarm{Metadata: ObjectMeta{Name: "x"}, Spec: SwarmSpec{Board: SwarmBoard{Collection: "b"}}}).Validate(); err == nil ||
		!strings.Contains(err.Error(), "at least one agent") {
		t.Fatal(err)
	}
}

func TestSwarmLeadAndVerify(t *testing.T) {
	base := func() Swarm {
		return Swarm{Metadata: ObjectMeta{Name: "x"}, Spec: SwarmSpec{
			Members: []SwarmMember{{Agent: "planner"}, {Agent: "worker", Roles: []string{"work"}}, {Agent: "checker"}},
			Board:   SwarmBoard{Collection: "b"},
			Roles:   []SwarmRole{{Name: "work"}},
			Lead:    &SwarmLead{Agent: "planner"},
			Verify:  &SwarmVerify{Agent: "checker", Per: VerifyTask, Required: true},
		}}
	}
	s := base()
	if err := s.Validate(); err != nil {
		t.Fatal(err)
	}
	if s.GoalRole("work") != RoleLead || !s.HasRole(RoleLead) || !slices.Contains(s.RolesOf("planner"), RoleLead) {
		t.Fatal("the goal should go to the lead")
	}
	if s.Spec.Lead.Tasks() != DefaultMaxTasks || s.Spec.Lead.Rounds() != DefaultMaxRounds || s.Spec.Lead.Stalls() != DefaultMaxStalls {
		t.Fatal("lead defaults")
	}
	for name, c := range map[string]struct {
		edit func(*Swarm)
		want string
	}{
		"verifier is a worker":  {func(s *Swarm) { s.Spec.Verify.Agent = "worker" }, "must not check its own work"},
		"verifier is the lead":  {func(s *Swarm) { s.Spec.Verify.Agent = "planner" }, "must not check its own plan"},
		"verifier not a member": {func(s *Swarm) { s.Spec.Verify.Agent = "ghost" }, "spec.verify.agent \"ghost\" is not in spec.members"},
		"lead not a member":     {func(s *Swarm) { s.Spec.Lead.Agent = "ghost" }, "spec.lead.agent \"ghost\""},
		"lead role declared": {func(s *Swarm) {
			s.Spec.Roles = append(s.Spec.Roles, SwarmRole{Name: RoleLead})
			s.Spec.Members[0].Roles = []string{RoleLead}
		}, "reserved for spec.lead"},
		"per task without lead": {func(s *Swarm) { s.Spec.Lead = nil }, "per task needs spec.lead"},
		"bad per":               {func(s *Swarm) { s.Spec.Verify.Per = "step" }, "must be goal or task"},
		"too many tasks":        {func(s *Swarm) { s.Spec.Lead.MaxTasks = 500 }, "maxTasks"},
		"too many stalls":       {func(s *Swarm) { s.Spec.Lead.MaxStalls = 50 }, "maxStalls"},
	} {
		s := base()
		c.edit(&s)
		if err := s.Validate(); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	s = base()
	s.Spec.Lead = nil
	s.Spec.Verify.Per = ""
	if err := s.Validate(); err != nil || s.GoalRole("") != "work" || s.HasRole(RoleLead) {
		t.Fatal(err)
	}
}

func TestSwarmMaxHold(t *testing.T) {
	s := Swarm{Metadata: ObjectMeta{Name: "x"}, Spec: SwarmSpec{
		Members: []SwarmMember{{Agent: "a", Roles: []string{"work", "quick"}}},
		Board:   SwarmBoard{Collection: "b"},
		Roles:   []SwarmRole{{Name: "work", MaxHold: "2h"}, {Name: "quick"}},
	}}
	if err := s.Validate(); err != nil || s.MaxHold("work") != 2*time.Hour || s.MaxHold("quick") != DefaultMaxHold {
		t.Fatal(err)
	}
	s.Spec.Roles[0].Lease, s.Spec.Roles[0].MaxHold = "3h", "2h"
	if err := s.Validate(); err == nil || !strings.Contains(err.Error(), "shorter than its lease") {
		t.Fatal(err)
	}
	s.Spec.Roles[0].MaxHold = "forever"
	if err := s.Validate(); err == nil || !strings.Contains(err.Error(), "maxHold") {
		t.Fatal(err)
	}
}
