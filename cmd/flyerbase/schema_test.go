package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// copyDir copies a directory tree for a test to edit.
func copyDir(t *testing.T, src string) string {
	t.Helper()
	dst := t.TempDir()
	err := filepath.WalkDir(src, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		if d.IsDir() {
			return os.MkdirAll(filepath.Join(dst, rel), 0o755)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dst, rel), b, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
	return dst
}

func TestSchemaDiff(t *testing.T) {
	const dir, goldens = "../../docs/schemas", "../../internal/event/testdata"
	var out strings.Builder
	if err := schemaCmd([]string{"diff", "-old-goldens", goldens, "-new-goldens", goldens, dir, dir}, &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "0 changes, none breaking") {
		t.Fatalf("output %q", out.String())
	}

	next := copyDir(t, dir)
	f := filepath.Join(next, "events", "hosting.v1.released.schema.json")
	b, _ := os.ReadFile(f)
	if err := os.WriteFile(f, []byte(strings.Replace(string(b), `"additionalProperties": false`, `"additionalProperties": true`, 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	nextGoldens := copyDir(t, goldens)
	if err := os.Remove(filepath.Join(nextGoldens, "hosting-released.json")); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	err := schemaCmd([]string{"diff", "-old-goldens", goldens, "-new-goldens", nextGoldens, dir, next}, &out)
	if !errors.Is(err, errBreaking) {
		t.Fatalf("err %v\n%s", err, out.String())
	}
	for _, want := range []string{"BREAKING dev.flyerbase.hosting.v1.released /additionalProperties", "GOLDEN golden hosting-released.json was removed"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output %q, want %q", out.String(), want)
		}
	}
}

func TestSchemaConsumers(t *testing.T) {
	dir := t.TempDir()
	write := func(name, s string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("ok.yaml", `apiVersion: v1
kind: ServiceAccount
metadata: {name: x}
---
apiVersion: flyerbase.dev/v1alpha1
kind: Function
metadata: {name: good}
spec:
  reads:
    - type: approval.v1.granted
      fields: [new.decision]
`)
	write("chart.yaml", "kind: Function\n{{ .Values.x }}\n")
	var out strings.Builder
	if err := schemaCmd([]string{"consumers", dir}, &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "1 Functions and Agents") {
		t.Fatalf("output %q", out.String())
	}
	write("bad.yaml", `apiVersion: flyerbase.dev/v1alpha1
kind: Agent
metadata: {name: typo}
spec:
  reads:
    - type: object.v1.finalised
    - type: object.v1.finalized
      fields: [bucket, owner]
`)
	out.Reset()
	err := schemaCmd([]string{"consumers", dir}, &out)
	if !errors.Is(err, errBreaking) {
		t.Fatalf("err %v\n%s", err, out.String())
	}
	for _, want := range []string{"Agent/typo: event does not match its schema: dev.flyerbase.object.v1.finalised has no schema", "data has no field owner"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output %q, want %q", out.String(), want)
		}
	}
}
