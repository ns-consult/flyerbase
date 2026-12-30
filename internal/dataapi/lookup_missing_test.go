package dataapi

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/ruledata"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// A path with a part that isn't there, such as the uid of a guest, is an error
// in a rule, and so is the data of a document that isn't there. An error is a
// no, also under a `!`. What is expected here is what Google's Firestore
// emulator (1.20.4) answers to a get and a create.
func TestRulesRefuseALookUpOfNothing(t *testing.T) {
	const (
		people = "/databases/$(database)/documents/people/"
		me     = people + "$(request.auth.uid)"
		owner  = people + "$(resource.data.owner)"
		absent = people + "$(resource.data.nobody)"
	)
	const guest, ann, cyd = 1, 2, 4 // ann is in people, cyd isn't
	cases := []struct {
		rule        string
		get, create int // who may
	}{
		{"exists(" + me + ")", ann, ann},
		{"!exists(" + me + ")", cyd, cyd},
		{"!existsAfter(" + me + ")", cyd, cyd},
		{"!(!exists(" + me + "))", ann, ann},
		{"!exists(" + me + ") || true", guest | ann | cyd, guest | ann | cyd},
		{"true || !exists(" + me + ")", guest | ann | cyd, guest | ann | cyd},
		{"request.auth == null || !exists(" + me + ")", guest | cyd, guest | cyd},
		{"request.auth != null && !exists(" + me + ")", cyd, cyd},
		{"!exists(" + me + ") || resource.data.open == true", guest | ann | cyd, cyd},
		{"!(exists(" + me + ") && resource.data.open == true)", cyd, cyd},
		{"!(resource.data.open == false && exists(" + me + "))", guest | ann | cyd, cyd},
		{"!exists(" + owner + ")", 0, 0},
		{"!exists(" + absent + ")", 0, 0},
		{"!exists(" + people + "cyd)", guest | ann | cyd, guest | ann | cyd},
		{"!exists(" + people + "$(id))", guest | ann | cyd, guest | ann | cyd},
		{"get(" + me + ").data.get('banned', 'no') == 'no'", ann, ann},
		{"!(get(" + me + ").data.get('banned', 'no') == 'yes')", ann, ann},
		{"get(" + people + "nobody).data.get('banned', 'no') == 'no'", 0, 0},
		{"getAfter(" + me + ").data.get('banned', 'no') == 'no'", ann, ann},
		{"get(" + me + ").data.get('role', 'none') == 'reader'", ann, ann},
	}
	var b strings.Builder
	b.WriteString("rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n")
	for i, c := range cases {
		fmt.Fprintf(&b, "    match /c%d/{id} { allow get, create: if %s; }\n", i, c.rule)
	}
	b.WriteString("  }\n}\n")
	f, _ := setupFirestoreRules(t, b.String())
	w := Principal{AuthType: event.AuthWorkload, ID: "srv"}
	if _, err := f.api.Create(t.Context(), w, "people/ann", map[string]any{"role": "reader"}, ""); err != nil {
		t.Fatal(err)
	}
	doc := map[string]any{"owner": "ann", "open": true}
	for i, c := range cases {
		for bit, p := range map[int]Principal{guest: {AuthType: event.AuthUnauthenticated, ID: "anonymous"}, ann: lookupUser("ann"), cyd: lookupUser("cyd")} {
			who := p.UID
			if who == "" {
				who = "a guest"
			}
			_, ok, err := f.api.Allowed(t.Context(), p, "get", fmt.Sprintf("c%d/d", i), doc, nil)
			if err != nil || ok != (c.get&bit != 0) {
				t.Errorf("get if %s: %s: %v (%v), want %v", c.rule, who, ok, err, c.get&bit != 0)
			}
			_, err = f.api.Create(t.Context(), p, fmt.Sprintf("c%d/n%d", i, bit), doc, "")
			if ok := err == nil; ok != (c.create&bit != 0) || err != nil && !errors.Is(err, ErrDenied) {
				t.Errorf("create if %s: %s: %v (%v), want %v", c.rule, who, ok, err, c.create&bit != 0)
			}
		}
	}
}

// While the store is down nobody can tell whether a document is there, so no
// rule may hold because it wasn't found.
func TestRulesFailWhenALookUpFails(t *testing.T) {
	const me = "/databases/$(database)/documents/people/$(request.auth.uid)"
	list := []string{
		"!exists(" + me + ")",
		"!existsAfter(" + me + ")",
		"!(existsAfter(" + me + ") && resource.data.open == true)",
		"!existsAfter(" + me + ") || getAfter(" + me + ").data.role == 'reader'",
		"!exists(" + me + ") || get(" + me + ").data.tags.toSet().size() > 1",
		"!exists(" + me + ") || get(" + me + ").data.name.trim() == 'cyd'",
	}
	a, _ := lookupFixture(t, list)
	doc := map[string]any{"open": true}
	ask := func(what string, want bool) {
		t.Helper()
		for i, r := range list {
			_, ok, err := a.Allowed(t.Context(), lookupUser("cyd"), "list", fmt.Sprintf("c%d/x", i), doc, nil)
			if ok != want || (err == nil) != want || err != nil && !errors.Is(err, rules.ErrUnavailable) {
				t.Errorf("%s: list if %s: %v (%v), want %v", what, r, ok, err, want)
			}
		}
	}
	ask("all is up", true)
	gone := &commitlog.Log{JS: a.Log.JS, Scope: subject.Scope{Project: "gone", Env: "gone", Database: "gone"}}
	eng := a.Rules.(*rules.Engine)
	loader := eng.Loader.(ruledata.Loader)
	loader.Log, a.Log = gone, gone
	eng.Loader = loader
	ask("the log is down", false)
}
