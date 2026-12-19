package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/config"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

func TestConfigCLI(t *testing.T) {
	nc, _ := testenv.NATS(t)
	url := nc.ConnectedUrl()
	run := func(stdin string, args ...string) string {
		t.Helper()
		var out bytes.Buffer
		if err := configCmd(append(args, "-nats", url), strings.NewReader(stdin), &out); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return out.String()
	}
	file := filepath.Join(t.TempDir(), "flags.json")
	v1 := `{"flags": {"banner": {"state": "ENABLED", "variants": {"a": "Hello", "b": "Hi"}, "defaultVariant": "a"}}}`
	if err := os.WriteFile(file, []byte(v1), 0o600); err != nil {
		t.Fatal(err)
	}
	if out := run("", "publish", "web", file); !strings.Contains(out, "published web revision") {
		t.Fatalf("publish: %q", out)
	}
	if out := run("", "publish", "web", file); !strings.Contains(out, "unchanged") {
		t.Fatalf("republish: %q", out)
	}
	var r config.Updated
	out := run(strings.Replace(v1, `"defaultVariant": "a"`, `"defaultVariant": "b"`, 1), "publish", "web", "-", "-json")
	if err := json.Unmarshal([]byte(out), &r); err != nil || r.PreviousRevision == "" || len(r.Changed) != 1 {
		t.Fatalf("publish from stdin: %q, %v", out, err)
	}
	if out := run("", "rollback", "web", r.PreviousRevision); !strings.Contains(out, "rolled back web revision "+r.PreviousRevision) {
		t.Fatalf("rollback: %q", out)
	}
	if out := run("", "get", "web"); !strings.Contains(out, `"defaultVariant": "a"`) {
		t.Fatalf("get after rollback: %q", out)
	}
	if out := run("", "history", "web"); strings.Count(out, "\n") != 4 || !strings.Contains(out, "(rollback)") {
		t.Fatalf("history: %q", out)
	}
	var stderrless bytes.Buffer
	if err := configCmd([]string{"get"}, nil, &stderrless); err == nil {
		t.Fatal("get without a set accepted")
	}
}
