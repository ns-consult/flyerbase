package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestContractCmd(t *testing.T) {
	const dir = "../../internal/contract/testdata"
	golden := filepath.Join(dir, "tickets.golden.yaml")
	var out, errb bytes.Buffer
	if err := contractCmd([]string{"render", dir}, &out, &errb); err != nil {
		t.Fatal(err, errb.String())
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if out.String() != string(want) {
		t.Fatalf("render differs from %s:\n%s", golden, out.String())
	}
	if !strings.Contains(errb.String(), "note: contract tickets: spec.events") {
		t.Fatalf("notes %q", errb.String())
	}

	out.Reset()
	if err := contractCmd([]string{"check", "-generated", golden, dir}, &out, &errb); err != nil || !strings.Contains(out.String(), "2 contracts compile") {
		t.Fatal(err, out.String())
	}
	stale := filepath.Join(t.TempDir(), "values.yaml")
	if err := os.WriteFile(stale, want[:len(want)/2], 0o600); err != nil {
		t.Fatal(err)
	}
	if err := contractCmd([]string{"check", "-generated", stale, dir}, &out, &errb); !errors.Is(err, errDrift) {
		t.Fatalf("stale values: %v", err)
	}
	if err := contractCmd([]string{"check", t.TempDir()}, &out, &errb); err == nil || !strings.Contains(err.Error(), "no Contract") {
		t.Fatalf("empty dir: %v", err)
	}
	if err := contractCmd([]string{"render", "-generated", golden, dir}, &out, &errb); err == nil {
		t.Fatal("render took -generated")
	}
}
