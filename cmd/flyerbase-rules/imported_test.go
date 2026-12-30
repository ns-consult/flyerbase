package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cedar-policy/cedar-go/types"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/ruledata"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

func importRules(t *testing.T, dir, matches string) {
	t.Helper()
	res, err := firestore.Translate("rules_version = '2';\nservice cloud.firestore {\n match /databases/{database}/documents {\n"+matches+"\n }\n}\n", firestore.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if err := res.WriteDir(dir); err != nil {
		t.Fatal(err)
	}
}

// With -imported the engine learns from paths.json which documents the
// rules look up, also from a ruleset that replaces the first one, and a
// ruleset without the file never becomes the live one.
func TestImported(t *testing.T) {
	_, js := testenv.NATS(t)
	ctx := context.Background()
	scope := subject.Scope{Project: "acme", Env: "dev", Database: "default"}
	log := &commitlog.Log{JS: js, Scope: scope}
	if err := log.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	for path, data := range map[string]map[string]any{
		"orgs/o1/members/ann": {"role": "editor"},
		"teams/t1":            {"lead": "bob"},
	} {
		ev, err := event.New(event.DocumentCreated, "documents/"+path, event.Origin{Source: "//t", AuthType: event.AuthSystem}, event.DocumentData{New: data})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := log.Append(ctx, path, commitlog.Any, ev); err != nil {
			t.Fatal(err)
		}
	}

	dir := filepath.Join(t.TempDir(), "rules")
	importRules(t, dir, `match /orgs/{org}/files/{f} { allow get: if get(/databases/$(database)/documents/orgs/$(org)/members/$(request.auth.uid)).data.role == 'editor'; }`)
	l := &ruledata.Imported{From: ruledata.Loader{Log: log}}
	w := &watcher{lib: &library{sets: map[string]*rules.RuleSet{}}, dir: dir, lookups: l}
	first, err := w.load(dir)
	if err != nil {
		t.Fatal(err)
	}
	w.eng, w.live = rules.New(first), first.Revision
	finds := func(typ, id, field, want string) bool {
		t.Helper()
		d, err := l.Load(ctx, types.NewEntityUID(types.EntityType(typ), types.String(id)))
		if err != nil {
			t.Fatal(err)
		}
		if d != nil && d.Attrs[field] != want {
			t.Fatalf("%s %s has %v", typ, id, d.Attrs)
		}
		return d != nil
	}
	if !finds("Orgs_Members", "o1/members/ann", "role", "editor") {
		t.Fatal("the member that the rules look up is not found")
	}
	if finds("Teams", "t1", "lead", "bob") {
		t.Fatal("a type that no rule looks up is read")
	}

	// New rules look up another collection. What the first ones looked up
	// stays, since a release pointer can go back to them.
	importRules(t, dir, `match /plans/{p} { allow get: if get(/databases/$(database)/documents/teams/$(p)).data.lead == request.auth.uid; }`)
	w.reload()
	if w.live == first.Revision {
		t.Fatal("the new rules are not live")
	}
	if !finds("Teams", "t1", "lead", "bob") || !finds("Orgs_Members", "o1/members/ann", "role", "editor") {
		t.Fatal("after a reload a looked-up document is not found")
	}

	second := w.live
	importRules(t, dir, `match /plans/{p} { allow get; }`)
	for name, broken := range map[string]string{"missing": "", "cut off": `{"version": 1, "types": [`} {
		p := filepath.Join(dir, firestore.ManifestFile)
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
		if broken != "" {
			if err := os.WriteFile(p, []byte(broken), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if w.reload(); w.live != second {
			t.Fatalf("%s paths.json: the ruleset is live", name)
		}
		if err := (&ruledata.Imported{}).Add(dir); err == nil || !strings.Contains(err.Error(), firestore.ManifestFile) {
			t.Fatalf("%s paths.json: %v", name, err)
		}
		if err := os.WriteFile(p, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}
