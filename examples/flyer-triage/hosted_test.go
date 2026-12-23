package flyertriage

import (
	"bytes"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/cedar-policy/cedar-go/x/exp/schema"
	"sigs.k8s.io/yaml"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/rules"
)

var update = flag.Bool("update", false, "rewrite deploy/demo/values-generated.yaml")

const (
	demoDir       = "../../deploy/demo"
	generatedFile = demoDir + "/values-generated.yaml"
	identityAuth  = "../../deploy/identity/auth-config.json"
)

// hostedRuleFiles are the hosted demo's rules: this example's, plus the
// demo host's own in rules/hosted (not loaded by make demo).
func hostedRuleFiles(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, dir := range []string{"rules", "rules/hosted"} {
		ents, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range ents {
			ext := filepath.Ext(e.Name())
			if e.IsDir() || (ext != ".cedar" && ext != ".cedarschema") {
				continue
			}
			b, err := os.ReadFile(filepath.Join(dir, e.Name()))
			if err != nil {
				t.Fatal(err)
			}
			if _, dup := out[e.Name()]; dup {
				t.Fatalf("two rule files named %s", e.Name())
			}
			out[e.Name()] = string(b)
		}
	}
	return out
}

// problemsValues are the shared problems contracts' release values
// (examples/problems): the desk needs their types, rules and indexes in the
// demo's Data API.
type problemsValues struct {
	Data  map[string]any `json:"data"`
	Rules struct {
		Files map[string]string `json:"files"`
	} `json:"rules"`
}

// addProblems adds the shared problems rules to the demo's, with one schema
// for both, and returns the contracts' data values.
func addProblems(t *testing.T, files map[string]string) map[string]any {
	t.Helper()
	b, err := os.ReadFile("../problems/contracts.values.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var v problemsValues
	if err := yaml.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	for name, body := range v.Rules.Files {
		if _, dup := files[name]; dup {
			t.Fatalf("the demo and the problems contracts both have a rule file %s", name)
		}
		files[name] = body
	}
	problems, err := os.ReadFile("../problems/rules/schema.cedarschema")
	if err != nil {
		t.Fatal(err)
	}
	files["schema.cedarschema"] = mergeSchemas(t, files["schema.cedarschema"], string(problems))
	return v.Data
}

// mergeSchemas is base plus add's own entities and actions. A ruleset has
// one schema and Cedar declares each name once, so where both name an
// entity base's stays, which must have every attribute add's has, and an
// action applies to what either says.
func mergeSchemas(t *testing.T, base, add string) string {
	t.Helper()
	var bs, as schema.Schema
	if err := bs.UnmarshalCedar([]byte(base)); err != nil {
		t.Fatal(err)
	}
	if err := as.UnmarshalCedar([]byte(add)); err != nil {
		t.Fatal(err)
	}
	b, a := bs.AST(), as.AST()
	for name, e := range a.Entities {
		if have, dup := b.Entities[name]; dup {
			for attr, typ := range e.Shape {
				if !reflect.DeepEqual(have.Shape[attr], typ) {
					t.Fatalf("entity %s: %s differs between the two schemas", name, attr)
				}
			}
			continue
		}
		b.Entities[name] = e
	}
	for name, act := range a.Actions {
		have, dup := b.Actions[name]
		if !dup {
			b.Actions[name] = act
			continue
		}
		for _, p := range act.AppliesTo.Principals {
			if !slices.Contains(have.AppliesTo.Principals, p) {
				have.AppliesTo.Principals = append(have.AppliesTo.Principals, p)
			}
		}
		for _, r := range act.AppliesTo.Resources { // actions declared together share one list
			if !slices.Contains(have.AppliesTo.Resources, r) {
				have.AppliesTo.Resources = append(have.AppliesTo.Resources, r)
			}
		}
	}
	for name, typ := range a.CommonTypes {
		if _, dup := b.CommonTypes[name]; !dup {
			b.CommonTypes[name] = typ
		}
	}
	out, err := schema.NewSchemaFromAST(b).MarshalCedar()
	if err != nil {
		t.Fatal(err)
	}
	return "// The demo's schema and examples/problems/rules/schema.cedarschema as one.\n" +
		strings.ReplaceAll(string(out), "\t", "  ")
}

// TestHostedDemo keeps deploy/demo in step with this example: the rules and
// model the Helm release gets, and the agent revisions the cluster's Auth
// API lists. Regenerate with:
//
//	go test ./examples/flyer-triage -run TestHostedDemo -update
func TestHostedDemo(t *testing.T) {
	files := hostedRuleFiles(t)
	data := addProblems(t, files)

	// The combined ruleset must load, as the rules service will load it.
	dir := t.TempDir()
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := rules.LoadDir(dir); err != nil {
		t.Fatalf("hosted demo rules: %v", err)
	}

	model, err := os.ReadFile("models/vision.yaml")
	if err != nil {
		t.Fatal(err)
	}
	// The weekend-guide swarm: the gateway and console read it from the
	// release, its members from the image, so both are this one file.
	guide, err := os.ReadFile("agents/guide/swarm.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v1alpha1.LoadSwarm("agents/guide/swarm.yaml"); err != nil {
		t.Fatal(err)
	}
	gen, err := yaml.Marshal(map[string]any{
		"data":  data,
		"rules": map[string]any{"files": files},
		"modelgw": map[string]any{
			"models": map[string]string{"vision.yaml": string(model)},
			"swarms": map[string]string{"weekend-guide.yaml": string(guide)},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	gen = append([]byte("# Generated by go test ./examples/flyer-triage -run TestHostedDemo -update. Do not edit.\n"), gen...)
	if *update {
		if err := os.WriteFile(generatedFile, gen, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	have, err := os.ReadFile(generatedFile)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(have, gen) {
		t.Errorf("%s is out of date: go test ./examples/flyer-triage -run TestHostedDemo -update", generatedFile)
	}

	cfg, err := auth.LoadConfig(identityAuth)
	if err != nil {
		t.Fatalf("%s: %v", identityAuth, err)
	}
	for name, file := range map[string]string{
		"flyer-extractor": "agents/extractor/agent.yaml",
		"flyer-checker":   "agents/checker/agent.yaml",
		"guide-lead":      "agents/guide/lead/agent.yaml",
		"guide-writer":    "agents/guide/writer/agent.yaml",
		"guide-reviewer":  "agents/guide/reviewer/agent.yaml",
	} {
		a, err := v1alpha1.LoadAgent(file)
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(cfg.Agents, func(g auth.Agent) bool { return g.Name == name })
		if i < 0 {
			t.Errorf("%s does not list agent %s", identityAuth, name)
			continue
		}
		if got, want := cfg.Agents[i].Revision, a.Revision(); got != want {
			t.Errorf("%s lists %s at revision %s; the manifest is %s: update the file", identityAuth, name, got, want)
		}
	}
}
