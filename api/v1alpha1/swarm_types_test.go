package v1alpha1

import (
	"errors"
	"os"
	"path/filepath"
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
