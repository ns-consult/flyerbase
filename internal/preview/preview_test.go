package preview

import (
	"os"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
)

// publisher reads the two Functions of the flyer triage example.
func publisher(t *testing.T) []v1alpha1.Function {
	t.Helper()
	raw, err := os.ReadFile("../../examples/flyer-triage/functions/publisher/function.yaml")
	if err != nil {
		t.Fatal(err)
	}
	fns, err := Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(fns) != 2 {
		t.Fatalf("decoded %d functions, want 2 (the ServiceAccount is skipped)", len(fns))
	}
	return fns
}

func TestPlanCopiesChangedFunctions(t *testing.T) {
	fns := publisher(t)
	fns[0].Labels = map[string]string{"app.kubernetes.io/instance": "demo", "flyerbase.dev/team": "web"}
	o := Options{PR: 42, SHA: "3f2c1e0", Repo: "https://github.com/ns-consult/flyerbase.git",
		Changed: []string{"examples/flyer-triage/functions/publisher/src/publisher.ts", "README.md"}}
	ps, err := Plan(fns, o)
	if err != nil {
		t.Fatal(err)
	}
	if len(ps) != 2 {
		t.Fatalf("got %d previews, want both publisher functions", len(ps))
	}
	p := ps[0]
	f := p.Function
	switch {
	case f.Name != "publisher-pr42" || f.Namespace != "fb-demo-dev" || p.Of != "publisher":
		t.Errorf("name %s/%s of %s", f.Namespace, f.Name, p.Of)
	case f.Spec.Trigger != nil:
		t.Error("a preview must not have a trigger")
	case f.Spec.Source.Revision != "3f2c1e0" || fns[0].Spec.Source.Revision != "main":
		t.Errorf("revision %q (original %q)", f.Spec.Source.Revision, fns[0].Spec.Source.Revision)
	case *f.Spec.Scaling.MaxScale != 1 || *f.Spec.Scaling.MinScale != 0:
		t.Errorf("scaling %+v", f.Spec.Scaling)
	case f.Labels[LabelPreview] != "pr-42" || f.Labels[LabelPreviewOf] != "publisher" || f.Labels["flyerbase.dev/team"] != "web":
		t.Errorf("labels %v", f.Labels)
	case f.Labels["app.kubernetes.io/instance"] != "":
		t.Error("a GitOps tracking label must not carry over")
	case p.Trigger != "fn-publisher":
		t.Errorf("trigger %q", p.Trigger)
	case p.StableURL != "http://publisher.fb-demo-dev.svc.cluster.local" ||
		p.PreviewURL != "http://publisher-pr42.fb-demo-dev.svc.cluster.local":
		t.Errorf("urls %s %s", p.StableURL, p.PreviewURL)
	}
	if fns[0].Spec.Trigger == nil {
		t.Error("planning must not change the original")
	}
	if Selector(42) != "flyerbase.dev/preview=pr-42" {
		t.Errorf("selector %q", Selector(42))
	}
}

func TestPlanSkipsUntouchedAndForeign(t *testing.T) {
	fns := publisher(t)
	base := Options{PR: 7, SHA: "abc", Repo: "https://github.com/ns-consult/flyerbase"}

	o := base
	o.Changed = []string{"examples/flyer-triage/functions/publisher-old/x.ts", "docs/functions.md"}
	if ps, _ := Plan(fns, o); len(ps) != 0 {
		t.Errorf("a sibling directory with a common prefix is not the function: %d previews", len(ps))
	}
	o.All = true
	if ps, _ := Plan(fns, o); len(ps) != 2 {
		t.Errorf("-all: %d previews", len(ps))
	}
	o = base
	o.Repo, o.All = "https://github.com/acme/other", true
	if ps, _ := Plan(fns, o); len(ps) != 0 {
		t.Errorf("another repository: %d previews", len(ps))
	}
	img := fns[0]
	img.Spec.Source, img.Spec.Image = nil, "ghcr.io/acme/p@sha256:0"
	o = base
	o.All = true
	if ps, _ := Plan([]v1alpha1.Function{img}, o); len(ps) != 0 {
		t.Error("an image function has nothing to build from the PR")
	}
	if _, err := Plan(fns, Options{PR: 0, SHA: "x"}); err == nil {
		t.Error("PR 0 should fail")
	}
}

func TestPlanFromArchive(t *testing.T) {
	ps, err := Plan(publisher(t), Options{PR: 5, SHA: "abc", Repo: "https://github.com/ns-consult/flyerbase", All: true,
		Archive: "http://source.ci.svc/{dir}.tar.gz?fn={name}"})
	if err != nil {
		t.Fatal(err)
	}
	src := ps[1].Function.Spec.Source
	if src.Archive != "http://source.ci.svc/publisher.tar.gz?fn=publisher-approvals" || src.Git != "" || src.Path != "" ||
		src.GitSecretName != "" || len(src.Env) != 1 {
		t.Errorf("source %+v", src)
	}
}

func TestNameFitsKnative(t *testing.T) {
	long := strings.Repeat("a", 60)
	if n := Name(long, 12345); len(n) > maxName || !strings.HasSuffix(n, "-pr12345") {
		t.Errorf("name %q (%d)", n, len(n))
	}
	if n := Name("abc-"+strings.Repeat("b", 31)+"-c", 1); strings.Contains(n, "--") {
		t.Errorf("name %q", n)
	}
}

func TestEncodeRoundTrips(t *testing.T) {
	ps, err := Plan(publisher(t), Options{PR: 3, SHA: "s", Repo: "https://github.com/ns-consult/flyerbase", All: true})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := Encode(ps)
	if err != nil {
		t.Fatal(err)
	}
	back, err := Decode(raw)
	if err != nil || len(back) != 2 || back[1].Name != "publisher-approvals-pr3" {
		t.Fatalf("decoded %+v, %v\n%s", back, err, raw)
	}
	var probe map[string]any
	if err := yaml.Unmarshal([]byte(strings.Split(string(raw), "---\n")[0]), &probe); err != nil || probe["status"] != nil {
		t.Errorf("first document has status or is invalid: %v %v", probe, err)
	}
}
