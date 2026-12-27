package main

import (
	"go/build"
	"path/filepath"
	"strings"
	"testing"
)

// Agents run this command some hundred times a day, so it has to start fast. What it
// imports costs time at each start, also where it isn't used: the Iceberg library alone reads
// files that took three quarters of that time.
//
// This reads the imports itself, since go list takes seven seconds for them on the
// checker's machine, which runs all tests here again and again.
func TestStartsWithoutIceberg(t *testing.T) {
	const module, iceberg = "github.com/ns-consult/flyerbase", "github.com/apache/iceberg-go"
	seen := map[string]bool{}
	var read func(pkg string)
	read = func(pkg string) {
		seen[pkg] = true
		p, err := build.ImportDir(filepath.Join("..", "..", filepath.FromSlash(strings.TrimPrefix(pkg, module))), 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, i := range p.Imports {
			if i == iceberg || strings.HasPrefix(i, iceberg+"/") {
				t.Errorf("flyerbase depends on %s, and that on %s: take an interface there, as internal/erasure does", pkg, i)
			}
			if strings.HasPrefix(i, module+"/") && !seen[i] {
				read(i)
			}
		}
	}
	read(module + "/cmd/flyerbase")
	if len(seen) < 10 {
		t.Errorf("there are only %d packages of this module, want all that flyerbase depends on", len(seen))
	}
}
