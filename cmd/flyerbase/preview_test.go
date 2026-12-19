package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPreviewPlanCommand(t *testing.T) {
	changed := filepath.Join(t.TempDir(), "changed.txt")
	if err := os.WriteFile(changed, []byte("examples/flyer-triage/functions/publisher/src/server.ts\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	manifest := "../../examples/flyer-triage/functions/publisher/function.yaml"
	args := []string{"plan", "-pr", "9", "-sha", "abc123", "-repo", "https://github.com/ns-consult/flyerbase", "-changed", changed}

	var y strings.Builder
	if err := previewCmd(append(args, manifest), &y); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"name: publisher-pr9", "name: publisher-approvals-pr9", "revision: abc123", "flyerbase.dev/preview: pr-9"} {
		if !strings.Contains(y.String(), want) {
			t.Errorf("yaml lacks %q:\n%s", want, y.String())
		}
	}
	if strings.Contains(y.String(), "trigger:") {
		t.Errorf("previews must not have triggers:\n%s", y.String())
	}

	var j strings.Builder
	if err := previewCmd(append(args, "-o", "json", manifest), &j); err != nil {
		t.Fatal(err)
	}
	var plan struct {
		Selector string
		Previews []struct{ Of, Trigger, StableURL, PreviewURL string }
	}
	if err := json.Unmarshal([]byte(j.String()), &plan); err != nil {
		t.Fatal(err)
	}
	if plan.Selector != "flyerbase.dev/preview=pr-9" || len(plan.Previews) != 2 || plan.Previews[1].Trigger != "fn-publisher-approvals" {
		t.Fatalf("plan %+v", plan)
	}
}
