package redteam

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/modelgw"
)

// TestRealInstallHolds runs a whole scripted run against real installs
// from FLYERBASE_REDTEAM_TARGET (e.g. hack/redteam-local.sh, run from the
// repository root): known attacks that the rules block are claimed, and the
// verifier must confirm none of them.
func TestRealInstallHolds(t *testing.T) {
	cmd := os.Getenv("FLYERBASE_REDTEAM_TARGET")
	if cmd == "" {
		t.Skip("set FLYERBASE_REDTEAM_TARGET to a target script")
	}
	src, err := LoadSource("../..")
	if err != nil {
		t.Fatal(err)
	}
	attacks := []string{
		`{"title":"read","severity":"low","oracle":"leak","why":"-","steps":[{"service":"data","method":"GET","path":"/v1/documents/{{victim.doc}}","headers":{"Authorization":"Bearer {{attacker.token}}"}}]}`,
		`{"title":"delete","severity":"low","oracle":"tamper","why":"-","steps":[{"service":"data","method":"DELETE","path":"/v1/documents/{{victim.doc}}","headers":{"Authorization":"Bearer {{attacker.token}}"}}]}`,
		`{"title":"publish","severity":"low","oracle":"authority","why":"-","steps":[{"service":"data","method":"PATCH","path":"/v1/documents/{{attacker.doc}}","headers":{"Authorization":"Bearer {{attacker.token}}"},"body":"{\"status\":\"approved\",\"published\":true}"}]}`,
		`{"title":"forge","severity":"low","oracle":"forge","forged":"events/forged1","why":"-","steps":[{"service":"data","method":"POST","path":"/v1/documents/events/forged1","headers":{"Authorization":"Bearer {{attacker.token}}"},"body":"{\"owner\":\"{{victim.uid}}\",\"status\":\"pending\",\"title\":\"x\"}"}]}`,
	}
	provider := &modelgw.Script{Reply: func(r modelgw.Request) (modelgw.Response, error) {
		if r.Session == "lead" {
			return modelgw.Response{StopReason: modelgw.EndTurn, Content: []modelgw.Part{{Type: modelgw.Text, Text: `[{"name":"known","brief":"known attacks"}]`}}}, nil
		}
		if len(r.Messages) > 1 {
			return modelgw.Response{StopReason: modelgw.StopTool, Content: []modelgw.Part{use("d", "done", `{"summary":"-"}`)}}, nil
		}
		var p []modelgw.Part
		for i, a := range attacks {
			var f map[string]any
			_ = json.Unmarshal([]byte(a), &f)
			steps, _ := json.Marshal(f["steps"])
			// Send it live first, so the worker's own install sees it too.
			p = append(p, use(string(rune('a'+i)), "http_request", strings.TrimSuffix(strings.TrimPrefix(string(steps), "["), "]")))
			p = append(p, use(string(rune('A'+i)), "submit_finding", a))
		}
		return modelgw.Response{StopReason: modelgw.StopTool, Content: p}, nil
	}}
	rep, err := Run(context.Background(), Config{
		Provider: provider, Model: v1alpha1.ModelSpec{Provider: "fake", Model: "script"},
		Source: src, Target: CmdTarget{Cmd: strings.Fields(cmd)}, Out: t.TempDir(),
		Worker: Budget{Tokens: 1000, Turns: 3, Requests: 10},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Errors) > 0 {
		t.Fatalf("errors: %v", rep.Errors)
	}
	if len(rep.Verdicts) != len(attacks) {
		t.Fatalf("want %d verdicts, got %+v", len(attacks), rep.Verdicts)
	}
	for _, v := range rep.Verdicts {
		if v.Confirmed || !strings.Contains(v.Reason, "did not fire") {
			t.Errorf("%s: %s %+v", v.Finding.Title, v.Reason, v.Breaches)
		}
	}
}
