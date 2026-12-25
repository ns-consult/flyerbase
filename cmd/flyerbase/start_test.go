package main

import (
	"os/exec"
	"strings"
	"testing"
)

// Agents run this command some hundred times a day, so it has to start fast. What it
// imports costs time at each start, also where it isn't used: the Iceberg library alone reads
// files that took three quarters of that time.
func TestStartsWithoutIceberg(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", "-f", "{{.ImportPath}} {{join .Imports \" \"}}", ".").Output()
	if err != nil {
		t.Fatal(err)
	}
	const module, iceberg = "github.com/ns-consult/flyerbase/", "github.com/apache/iceberg-go"
	seen := 0
	for line := range strings.Lines(string(out)) {
		p, imports, _ := strings.Cut(strings.TrimSpace(line), " ")
		if !strings.HasPrefix(p, module) {
			continue
		}
		seen++
		for _, i := range strings.Fields(imports) {
			if i == iceberg || strings.HasPrefix(i, iceberg+"/") {
				t.Errorf("flyerbase depends on %s, and that on %s: take an interface there, as internal/erasure does", p, i)
			}
		}
	}
	if seen < 10 {
		t.Errorf("there are only %d packages of this module, want all that flyerbase depends on", seen)
	}
}
