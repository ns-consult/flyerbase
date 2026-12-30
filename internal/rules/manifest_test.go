package rules_test

import (
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/ns-consult/flyerbase/internal/rollout"
	"github.com/ns-consult/flyerbase/internal/rules"
)

func rulesetWith(t *testing.T, manifest string) *rules.RuleSet {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"s.cedarschema": `entity User; entity Doc; action get appliesTo { principal: User, resource: Doc, context: { "now": __cedar::String } };`,
		"p.cedar":       `@id("all") permit(principal, action, resource);`,
	}
	if manifest != "" {
		files["paths.json"] = manifest
	}
	for name, src := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	return rs
}

func TestManifestCountsIntoTheRevision(t *testing.T) {
	plain, one, two := rulesetWith(t, ""), rulesetWith(t, `{"a":1}`), rulesetWith(t, `{"a":2}`)
	if one.Revision == two.Revision || one.Revision == plain.Revision {
		t.Errorf("revisions %s, %s, %s", plain.Revision, one.Revision, two.Revision)
	}
	// A bundle or a pointer from before names the revision without it.
	if !one.Is(plain.Revision) || !one.Is(one.Revision) || one.Is(two.Revision) || one.Is("") || plain.Is("") {
		t.Error("Is")
	}
}

func TestRequestShapedForAnotherRuleset(t *testing.T) {
	one, two := rulesetWith(t, `{"a":1}`), rulesetWith(t, `{"a":2}`)
	eng := rules.New(one)
	srv := httptest.NewServer(rules.Handler(eng))
	defer srv.Close()
	c := &rules.Client{BaseURL: srv.URL}
	ctx := t.Context()
	req := func(manifest string) rules.Request {
		return rules.Request{Subject: rules.Ref{Type: "User", ID: "u"}, Action: "get", Resource: rules.Ref{Type: "Doc", ID: "d", Properties: map[string]any{}}, Manifest: manifest}
	}
	for _, m := range []string{"", one.ManifestID} {
		if d, err := c.Evaluate(ctx, req(m)); err != nil || !d.Allow {
			t.Errorf("manifest %q: %+v, %v", m, d, err)
		}
	}
	var me *rules.ManifestError
	if _, err := c.Evaluate(ctx, req(two.ManifestID)); !errors.As(err, &me) || me.Want != one.ManifestID {
		t.Errorf("another manifest: %v", err)
	}
	if _, err := c.EvaluateAll(ctx, []rules.Request{req(""), req(two.ManifestID)}); !errors.As(err, &me) {
		t.Errorf("another manifest in a batch: %v", err)
	}
	if _, err := c.Plan(ctx, rules.PlanRequest{Subject: rules.Ref{Type: "User", ID: "u"}, Action: "get", ResourceType: "Doc", Manifest: two.ManifestID}); !errors.As(err, &me) {
		t.Errorf("a plan: %v", err)
	}
	// Without a resource it only asks for the manifest.
	probe := req(one.ManifestID)
	probe.Resource = rules.Ref{}
	if d, err := c.Evaluate(ctx, probe); err != nil || d.Allow {
		t.Errorf("a probe: %+v, %v", d, err)
	}

	if b, id, err := c.Manifest(ctx, ""); err != nil || string(b) != `{"a":1}` || id != one.ManifestID {
		t.Errorf("the live manifest: %s, %s, %v", b, id, err)
	}
	if _, _, err := c.Manifest(ctx, two.ManifestID); !errors.Is(err, rules.ErrNoManifest) {
		t.Errorf("a manifest that no ruleset has: %v", err)
	}
	eng.Stage("r", two, rollout.Traffic{Stable: one.Revision, Mirror: true})
	if b, _, err := c.Manifest(ctx, two.ManifestID); err != nil || string(b) != `{"a":2}` {
		t.Errorf("the candidate's: %s, %v", b, err)
	}
	// The shadow can't be asked, and the decision stands.
	if d, err := c.Evaluate(ctx, req(one.ManifestID)); err != nil || !d.Allow {
		t.Errorf("beside a shadow: %+v, %v", d, err)
	}
	if _, _, err := (&rules.Client{BaseURL: srv.URL}).Manifest(ctx, "m-nothing"); !errors.Is(err, rules.ErrNoManifest) {
		t.Errorf("unknown: %v", err)
	}
}

// While an install changes from its own rules to imported ones, the new data
// service can still reach a replica with the old rules.
func TestRequestForImportedRulesBeforeTheyAreThere(t *testing.T) {
	srv := httptest.NewServer(rules.Handler(rules.New(rulesetWith(t, ""))))
	defer srv.Close()
	c := &rules.Client{BaseURL: srv.URL}
	user := rules.Ref{Type: "User", ID: "u"}
	for _, tc := range []struct {
		manifest, resource string
		want               error
	}{
		{"m-new", "Users_Notes", rules.ErrUnavailable},
		{"", "Users_Notes", rules.ErrBadInput},
		{"m-new", "Doc", nil}, // imported before rulesets had a manifest
	} {
		_, err := c.Evaluate(t.Context(), rules.Request{Subject: user, Action: "get", Resource: rules.Ref{Type: tc.resource, ID: "d", Properties: map[string]any{}}, Manifest: tc.manifest})
		if !errors.Is(err, tc.want) {
			t.Errorf("manifest %q, %s: %v, want %v", tc.manifest, tc.resource, err, tc.want)
		}
		_, err = c.Plan(t.Context(), rules.PlanRequest{Subject: user, Action: "get", ResourceType: tc.resource, Manifest: tc.manifest})
		if !errors.Is(err, tc.want) {
			t.Errorf("a plan with manifest %q, %s: %v, want %v", tc.manifest, tc.resource, err, tc.want)
		}
	}
}
