package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ns-consult/flyerbase/internal/subject"
)

func TestReplayTrigger(t *testing.T) {
	scope := subject.Scope{Project: "demo", Env: "dev", Database: "default"}
	file := filepath.Join(t.TempDir(), "triggers.json")
	cfg := `{"triggers":[{"name":"fn-publisher","stream":"S","filter":"f.>","types":["x"],"url":"http://p"}]}`
	if err := os.WriteFile(file, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	tr, err := replayTrigger(file, "fn-publisher", "", scope, "", "")
	if err != nil || tr.Stream != "S" || tr.Filter != "f.>" || len(tr.Types) != 1 {
		t.Fatalf("from file: %+v, %v", tr, err)
	}
	if _, err := replayTrigger(file, "missing", "", scope, "", ""); err == nil {
		t.Error("an unknown trigger name should fail")
	}
	tr, err = replayTrigger("", "", "events/{id}", scope, "", "")
	if err != nil || tr.Stream != scope.Stream() || tr.Filter == "" {
		t.Fatalf("from document: %+v, %v", tr, err)
	}
	if _, err := replayTrigger("", "", "", scope, "", ""); err == nil {
		t.Error("no events named should fail")
	}
}
