package v1alpha1

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestContractValidate(t *testing.T) {
	ok := Contract{Metadata: ObjectMeta{Name: "tickets"}, Spec: ContractSpec{
		Owner:   "support",
		Storage: ContractStorage{Collection: "tickets", EntityType: "Ticket", Indexes: [][]string{{"status", "createdAt desc"}}},
		Serving: ContractServing{API: true},
		Events:  ContractEvents{Retention: "90d"},
	}}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	bad := ok
	bad.Metadata.Name = "Tickets"
	bad.Spec = ContractSpec{
		Storage:    ContractStorage{Collection: "a/b", EntityType: "ticket", Indexes: [][]string{{"status"}, {"a", "b sideways"}}},
		Serving:    ContractServing{Search: &ContractSearch{}},
		Events:     ContractEvents{Retention: "-1d"},
		Schema:     &ContractSchema{Compatibility: "sometimes"},
		Governance: ContractGovernance{Audit: "maybe"},
		Metadata:   ContractMetadata{Sensitivity: "secret", Purpose: []string{"Support Desk"}},
		Share:      []ContractShare{{Project: "x"}},
	}
	err := bad.Validate()
	if !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	for _, w := range []string{
		"metadata.name", "spec.owner", "spec.schema.ref", "compatibility", "collection", "entityType \"ticket\"",
		"indexes[0] needs", "\"b sideways\"", "retention", "search.fields", "search.model", "dimensions",
		"governance.audit", "sensitivity", "purpose", "share[0]",
	} {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("error lacks %q: %v", w, err)
		}
	}
	// Serving needs an entity type, since a collection with none is closed.
	ok.Spec.Storage.EntityType = ""
	if err := ok.Validate(); err == nil || !strings.Contains(err.Error(), "entityType is required") {
		t.Fatal(err)
	}
}

func TestParseRetention(t *testing.T) {
	for in, want := range map[string]time.Duration{"90d": 90 * 24 * time.Hour, "12h": 12 * time.Hour} {
		if d, err := ParseRetention(in); err != nil || d != want {
			t.Errorf("%s: %v %v", in, d, err)
		}
	}
	for _, in := range []string{"0d", "d", "x", "-3h"} {
		if _, err := ParseRetention(in); err == nil {
			t.Errorf("%s accepted", in)
		}
	}
}
