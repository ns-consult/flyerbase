package main

import (
	"os"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/checker"
)

func TestParse(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("GOCACHE", "/cache")
	c, err := parse([]string{"-dir", dir})
	if err != nil || c.dir != dir || c.addr != ":8888" || c.maxJob != checker.DefaultMaxJob || c.warmCache != "" {
		t.Fatalf("%+v %v", c, err)
	}
	if c, err = parse([]string{"-dir", dir, "-warm-cache", dir}); err != nil || c.warmCache != dir || c.goCache != "/cache" {
		t.Fatalf("%+v %v", c, err)
	}
	for _, args := range [][]string{
		{"-dir", dir + "/nowhere"},
		{"-dir", dir, "-max-job", "0"},
		{"-dir", dir, "-warm-cache", dir + "/nowhere"},
		{"-dir", dir, "-warm-cache", os.Args[0]},
	} {
		if _, err := parse(args); err == nil || !strings.Contains(err.Error(), args[len(args)-2]) {
			t.Errorf("%v: %v", args, err)
		}
	}
	for v, ok := range map[string]bool{"": true, "4294967296": true, "4Gi": false, "0": false, "-1": false} {
		t.Setenv(memoryEnv, v)
		if c, err := parse([]string{"-dir", dir}); (err == nil) != ok || ok && (c.memory > 0) != (v != "") || !ok && !strings.Contains(err.Error(), memoryEnv) {
			t.Errorf("%s=%q: %+v %v", memoryEnv, v, c, err)
		}
	}
	t.Setenv(memoryEnv, "")
	t.Setenv("GOCACHE", "")
	if _, err := parse([]string{"-dir", dir, "-warm-cache", dir}); err == nil || !strings.Contains(err.Error(), "GOCACHE") {
		t.Errorf("a warm cache and no GOCACHE: %v", err)
	}
}
