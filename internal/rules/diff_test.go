package rules

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestDiff(t *testing.T) {
	live, err := LoadDir("testdata/ruleset")
	if err != nil {
		t.Fatal(err)
	}
	cand := candidateRuleSet(t)
	in := `# recorded traffic
{"subject":{"type":"User","id":"bob"},"action":"get","resource":{"type":"Post","id":"public"}}
{"specversion":"1.0","type":"dev.flyerbase.decision.v1.made","data":{"subject":{"type":"User","id":"zed"},"action":"get","resource":{"type":"Post","id":"public"},"decision":true}}
{"specversion":"1.0","type":"dev.flyerbase.decision.v1.diverged","data":{}}
{"subject":{"type":"User","id":"alice"},"action":"get","resource":{"type":"Post","id":"draft"}}
{"subject":{"type":"User","id":"bob"},"action":"fly","resource":{"type":"Post","id":"draft"}}
`
	reqs, err := ReadRequests(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	if len(reqs) != 4 {
		t.Fatalf("read %d requests, want 4", len(reqs))
	}
	rep, err := Diff(context.Background(), live, cand, fixtureLoader(t), time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC), reqs)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Total != 4 || rep.Skipped != 1 || rep.Revoked != 2 || rep.Granted != 0 || len(rep.Flips) != 2 {
		t.Fatalf("%+v", rep)
	}
	if rep.ByPolicy["public-read"] != 2 || rep.ByAction["get"] != 2 {
		t.Fatalf("by policy %v, by action %v", rep.ByPolicy, rep.ByAction)
	}
	md := rep.Markdown(1)
	for _, want := range []string{"**2 of 4**", "`public-read` | 2", "`User::bob`", "and 1 more"} {
		if !strings.Contains(md, want) {
			t.Errorf("markdown lacks %q:\n%s", want, md)
		}
	}
	same, _ := Diff(context.Background(), live, live, fixtureLoader(t), time.Now(), reqs)
	if !strings.Contains(same.Markdown(10), "No decision changes") {
		t.Error(same.Markdown(10))
	}
}
