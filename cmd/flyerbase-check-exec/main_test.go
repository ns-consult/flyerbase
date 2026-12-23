package main

import (
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/checker"
)

func TestParse(t *testing.T) {
	dir := t.TempDir()
	c, err := parse([]string{"-dir", dir})
	if err != nil || c.dir != dir || c.addr != ":8888" || c.maxJob != checker.DefaultMaxJob {
		t.Fatalf("%+v %v", c, err)
	}
	for _, args := range [][]string{
		{"-dir", dir + "/nowhere"},
		{"-dir", dir, "-max-job", "0"},
	} {
		if _, err := parse(args); err == nil || !strings.Contains(err.Error(), args[len(args)-2]) {
			t.Errorf("%v: %v", args, err)
		}
	}
}
