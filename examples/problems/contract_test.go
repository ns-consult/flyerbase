package problems

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ns-consult/flyerbase/internal/contract"
	"github.com/ns-consult/flyerbase/internal/rules"
)

// The contracts compile, the committed values are current, and the
// rules files they generate load with the release's schema as one strict
// ruleset, the way flyerbase-rules loads them.
func TestContracts(t *testing.T) {
	cs, err := contract.LoadPaths("contracts")
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) != 30 {
		t.Fatalf("%d contracts, want 30", len(cs))
	}
	res, err := contract.Compile(cs)
	if err != nil {
		t.Fatal(err)
	}
	got, err := res.Values.YAML()
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile("contracts.values.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Fatal("contracts.values.yaml is stale: go run ./cmd/flyerbase contract render examples/problems/contracts > examples/problems/contracts.values.yaml")
	}

	for coll, typ := range map[string]string{
		"problems": "Problem", "tasks": "Task", "specs": "Spec", "locks": "Lock", "cards": "Card", "attacks": "Attack", "holders": "Holder",
		"leases": "Lease", "releases": "Release", "handins": "Handin", "verdicts": "Verdict", "rejections": "Rejection", "releaseApprovals": "ReleaseApproval", "admissions": "Admission", "demoAnswers": "DemoAnswer", "ideas": "Idea", "ideaSays": "IdeaSay", "holdouts": "Holdout",
		"holdoutRuns": "HoldoutRun", "summaries": "Summary", "feeds": "Feed", "branches": "Branch", "presence": "Presence", "notes": "Note", "readings": "Reading",
		"opinions": "Opinion", "splits": "Split", "limits": "AgentLimit", "alerts": "PersonAlerts", "upheld": "UpheldTests",
	} {
		if res.Values.Data.Types[coll] != typ {
			t.Errorf("data.types.%s = %q, want %s", coll, res.Values.Data.Types[coll], typ)
		}
	}

	dir := t.TempDir()
	schema, err := os.ReadFile("rules/schema.cedarschema")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "schema.cedarschema"), schema, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, body := range res.Values.Rules.Files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	gen, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	src, err := rules.LoadDir("rules")
	if err != nil {
		t.Fatal(err)
	}
	if gen.Revision != src.Revision {
		t.Fatalf("generated ruleset %s differs from rules/ %s", gen.Revision, src.Revision)
	}
}
