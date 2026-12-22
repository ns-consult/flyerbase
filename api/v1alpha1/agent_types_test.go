package v1alpha1

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadAgent(t *testing.T) {
	dir := t.TempDir()
	write := func(name, s string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	write("prompt.md", "Read the flyer.")
	f := write("agent.yaml", `
apiVersion: flyerbase.dev/v1alpha1
kind: Agent
metadata: { name: flyer-extractor }
spec:
  model: { ref: vision }
  prompt: { file: prompt.md }
  triggers:
    - { type: dev.flyerbase.object.v1.finalized, subject: "objects/uploads/flyers/**" }
  tools:
    - { platform: data.create, collections: [events] }
  delegation: { mode: onBehalfOf, maxHops: 3 }
`)
	a, err := LoadAgent(f)
	if err != nil {
		t.Fatal(err)
	}
	if a.Spec.Prompt.Text != "Read the flyer." {
		t.Fatalf("prompt %q", a.Spec.Prompt.Text)
	}
	if !a.Matches("dev.flyerbase.object.v1.finalized", "objects/uploads/flyers/alice/a.png") ||
		a.Matches("dev.flyerbase.object.v1.finalized", "objects/uploads/other/a.png") ||
		a.Matches("dev.flyerbase.object.v1.deleted", "objects/uploads/flyers/alice/a.png") {
		t.Fatal("trigger matching")
	}
	r1 := a.Revision()
	a.Spec.Prompt.Text += " Carefully."
	if a.Revision() == r1 {
		t.Fatal("prompt change must change the revision")
	}

	// Reads must match the event schemas, or the revision is refused.
	a.Spec.Reads = []EventRead{{Type: "object.v1.finalized", Fields: []string{"bucket", "name"}}}
	if err := a.Validate(); err != nil {
		t.Fatal(err)
	}
	r2 := a.Revision()
	a.Spec.Reads = []EventRead{{Type: "object.v1.finalised"}, {Type: "object.v1.finalized", Fields: []string{"owner"}}}
	err = a.Validate()
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "spec.reads[0]") ||
		!strings.Contains(err.Error(), "spec.reads[1]") || !strings.Contains(err.Error(), "no field owner") {
		t.Fatalf("bad reads: %v", err)
	}
	if a.Revision() == r2 {
		t.Fatal("a reads change must change the revision")
	}

	// Risk is "high" or unset: a typo must not silently drop the approval.
	a.Spec.Reads = nil
	a.Spec.Tools[0].Risk = RiskHigh
	if err := a.Validate(); err != nil {
		t.Fatal(err)
	}
	a.Spec.Tools[0].Risk = "High"
	if err := a.Validate(); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "spec.tools[0]: risk") {
		t.Fatalf("bad risk: %v", err)
	}

	bad := write("bad.yaml", "apiVersion: flyerbase.dev/v1alpha1\nkind: Agent\nmetadata: {name: x}\nspec: {surprise: 1}\n")
	if _, err := LoadAgent(bad); err == nil {
		t.Fatal("unknown fields must be rejected")
	}
}

func TestMatchPath(t *testing.T) {
	for _, c := range []struct {
		pat, p string
		want   bool
	}{
		{"documents/events/*", "documents/events/e1", true},
		{"documents/events/*", "documents/events/e1/x/y", false},
		{"a/**", "a/b/c", true},
		{"a/**", "a", false},
		{"a/b", "a/b", true},
	} {
		if MatchPath(c.pat, c.p) != c.want {
			t.Errorf("%s %s", c.pat, c.p)
		}
	}
}

func TestLoadModelDimensions(t *testing.T) {
	dir := t.TempDir()
	load := func(dims string) (*Model, error) {
		p := filepath.Join(dir, "m.yaml")
		s := "apiVersion: flyerbase.dev/v1alpha1\nkind: Model\nmetadata: { name: embeddings }\nspec: { provider: hash, model: hash-1" + dims + " }\n"
		if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
		return LoadModel(p)
	}
	if m, err := load(", dimensions: 768"); err != nil || m.Spec.Dimensions != 768 {
		t.Fatalf("%v %v", m, err)
	}
	for _, bad := range []string{", dimensions: -1", ", dimensions: 20000"} {
		if _, err := load(bad); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", bad, err)
		}
	}
}
