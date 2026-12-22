package main

import (
	"strings"
	"testing"
	"time"
)

func TestParse(t *testing.T) {
	c, err := parse([]string{"-executor", "http://localhost:8888", "-max-timeout", "10s"})
	if err != nil || c.limits.MaxTimeout != 10*time.Second || c.addr != ":8080" {
		t.Fatalf("%+v %v", c, err)
	}
	if c, err := parse([]string{"-warm-pool", "python"}); err != nil || c.warmPool != "python" {
		t.Fatalf("%+v %v", c, err)
	}
	for _, args := range [][]string{nil, {"-executor", "localhost:8888"}, {"-executor", "http://x", "-warm-pool", "p"}} {
		if _, err := parse(args); err == nil || !strings.Contains(err.Error(), "-executor") {
			t.Errorf("%v: %v", args, err)
		}
	}
}
