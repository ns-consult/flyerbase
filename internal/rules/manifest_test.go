package rules_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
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

type divergedSink struct{ n int }

func (*divergedSink) Record(context.Context, rules.Request, rules.Decision)              {}
func (s *divergedSink) Diverged(_ context.Context, _ rules.Request, _, _ rules.Decision) { s.n++ }

// A shadow with another manifest is asked if the caller can shape the request
// for it, and whatever becomes of that, the decision stands.
func TestShadowWithAnotherManifest(t *testing.T) {
	one, two := rulesetWith(t, `{"a":1}`), rulesetWith(t, `{"a":2}`)
	eng := rules.New(one)
	eng.Stage("r", two, rollout.Traffic{Stable: one.Revision, Mirror: true})
	h, broken := rules.Handler(eng), false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if broken && r.URL.Path == "/access/v1/shadow" {
			http.Error(w, "no", http.StatusInternalServerError)
			return
		}
		h.ServeHTTP(w, r)
	}))
	defer srv.Close()
	req := rules.Request{Subject: rules.Ref{Type: "User", ID: "u"}, Action: "get", Resource: rules.Ref{Type: "Doc", ID: "d", Properties: map[string]any{}}, Manifest: one.ManifestID}
	for name, az := range map[string]interface {
		Evaluate(context.Context, rules.Request) (rules.Decision, error)
		EvaluateAll(context.Context, []rules.Request) ([]rules.Decision, error)
	}{"engine": eng, "client": &rules.Client{BaseURL: srv.URL}} {
		for _, tc := range []struct {
			what    string
			settled *bool
			err     error
			broken  bool
			unknown bool // to the shadow, which is a divergence
			want    int
		}{
			{what: "the same answer"},
			{what: "settled the same way", settled: new(true)},
			{what: "settled otherwise", settled: new(false), want: 1},
			{what: "an action that the shadow doesn't know", unknown: true, want: 1},
			{what: "can't be shaped", err: errors.New("no")},
			{what: "the service fails", settled: new(false), broken: true},
		} {
			if tc.broken && name == "engine" {
				continue
			}
			sink := &divergedSink{}
			eng.Sink, broken = sink, tc.broken
			asked := ""
			r := req
			r.Reshape = func(_ context.Context, manifest string) (rules.Request, *bool, error) {
				asked = manifest
				again := req
				if tc.unknown {
					again.Action = "nothing"
				}
				return again, tc.settled, tc.err
			}
			if d, err := az.Evaluate(t.Context(), r); err != nil || !d.Allow || d.Revision != one.Revision || d.Shadow != nil {
				t.Errorf("%s, %s: %+v, %v", name, tc.what, d, err)
			}
			if asked != two.ManifestID || sink.n != tc.want {
				t.Errorf("%s, %s: shaped for %q, %d divergences", name, tc.what, asked, sink.n)
			}
			sink.n = 0
			ds, err := az.EvaluateAll(t.Context(), []rules.Request{req, r, r})
			if err != nil || len(ds) != 3 || slices.ContainsFunc(ds, func(d rules.Decision) bool { return !d.Allow || d.Shadow != nil }) {
				t.Errorf("%s, %s, three at once: %+v, %v", name, tc.what, ds, err)
			}
			if sink.n != 2*tc.want {
				t.Errorf("%s, %s, three at once: %d divergences", name, tc.what, sink.n)
			}
		}
	}

	// The rollout ends before the question comes.
	sink := &divergedSink{}
	eng.Sink = sink
	eng.Stage("r", nil, rollout.Traffic{})
	eng.Shadow(t.Context(), []rules.ShadowQuestion{{Request: req, Revision: two.Revision, Settled: new(false), Enforced: rules.Decision{Allow: true}}})
	if sink.n != 0 {
		t.Error("compared with a ruleset that isn't in use any more")
	}
}
