package rules

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/cedar-policy/cedar-go/types"
)

// fixtureLoader turns the Cedar-JSON fixtures shared with the spike into the
// plain shape a document store would hold: references as bare ids,
// datetimes as RFC 3339 strings.
func fixtureLoader(t testing.TB) MapLoader {
	raw, err := os.ReadFile("testdata/fixtures.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Entities []struct {
			UID     struct{ Type, ID string }
			Attrs   map[string]any
			Parents []struct{ Type, ID string }
		}
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	var plain func(v any) any
	plain = func(v any) any {
		switch x := v.(type) {
		case map[string]any:
			if e, ok := x["__entity"].(map[string]any); ok {
				return e["id"]
			}
			if e, ok := x["__extn"].(map[string]any); ok {
				return e["arg"]
			}
			out := map[string]any{}
			for k, vv := range x {
				out[k] = plain(vv)
			}
			return out
		case []any:
			out := make([]any, len(x))
			for i, vv := range x {
				out[i] = plain(vv)
			}
			return out
		}
		return v
	}
	m := MapLoader{}
	for _, e := range f.Entities {
		var parents []types.EntityUID
		for _, p := range e.Parents {
			parents = append(parents, types.NewEntityUID(types.EntityType(p.Type), types.String(p.ID)))
		}
		attrs, _ := plain(e.Attrs).(map[string]any)
		if attrs == nil {
			attrs = map[string]any{}
		}
		m[types.NewEntityUID(types.EntityType(e.UID.Type), types.String(e.UID.ID))] = Loaded{Attrs: attrs, Parents: parents}
	}
	return m
}

func engine(t testing.TB) *Engine {
	rs, err := LoadDir("testdata/ruleset")
	if err != nil {
		t.Fatal(err)
	}
	e := New(rs)
	e.Loader = fixtureLoader(t)
	return e
}

func ref(s string) Ref {
	typ, id, _ := strings.Cut(s, "::")
	return Ref{Type: typ, ID: id}
}

// TestSpikeCases runs the 36 cases from the Cedar spike through the Go
// engine, with entities loaded by the engine rather than passed in.
func TestSpikeCases(t *testing.T) {
	raw, _ := os.ReadFile("testdata/cases.json")
	var cases []struct {
		Rule          int
		Name, P, A, R string
		Ctx           map[string]any
		Now, Expect   string
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	e := engine(t)
	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			now := "2026-12-17T12:00:00Z"
			if c.Now != "" {
				now = c.Now
			}
			ts, _ := time.Parse(time.RFC3339, now)
			e.Now = func() time.Time { return ts }
			d, err := e.Evaluate(context.Background(), Request{Subject: ref(c.P), Action: c.A, Resource: ref(c.R), Context: c.Ctx})
			if err != nil {
				t.Fatal(err)
			}
			got := map[bool]string{true: "Allow", false: "Deny"}[d.Allow]
			if got != c.Expect {
				t.Fatalf("rule %d: got %s, want %s (reasons %v, errors %v)", c.Rule, got, c.Expect, d.Reasons, d.Errors)
			}
		})
	}
}

func TestProposedDocumentOnCreate(t *testing.T) {
	e := engine(t)
	create := func(owner string) bool {
		d, err := e.Evaluate(context.Background(), Request{
			Subject: Ref{Type: "User", ID: "bob"}, Action: "create",
			Resource: Ref{Type: "Post", ID: "new", Properties: map[string]any{
				"owner": owner, "visibility": "private", "published": false, "readers": []any{},
				"untyped": "ignored", // fields the schema does not declare are dropped
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return d.Allow
	}
	if !create("bob") || create("alice") {
		t.Fatal("create should be allowed only with self as owner")
	}
}

func TestBadInput(t *testing.T) {
	e := engine(t)
	_, err := e.Evaluate(context.Background(), Request{Subject: ref("User::bob"), Action: "fly", Resource: ref("Post::draft")})
	if !IsBadInput(err) {
		t.Fatalf("unknown action: %v", err)
	}
	_, err = e.Evaluate(context.Background(), Request{Subject: ref("User::bob"), Action: "create",
		Resource: Ref{Type: "Post", ID: "x", Properties: map[string]any{"owner": "bob"}}})
	if !IsBadInput(err) {
		t.Fatalf("missing required attributes: %v", err)
	}
}

func TestCallerCannotSetNow(t *testing.T) {
	e := engine(t)
	ts, _ := time.Parse(time.RFC3339, "2027-06-01T00:00:00Z") // after the share expired
	e.Now = func() time.Time { return ts }
	d, _ := e.Evaluate(context.Background(), Request{Subject: ref("User::bob"), Action: "get",
		Resource: ref("Post::timeboxed"), Context: map[string]any{"now": "2026-01-01T00:00:00Z"}})
	if d.Allow {
		t.Fatal("caller-supplied now must be ignored")
	}
}

func TestRevisionAndSwap(t *testing.T) {
	a, _ := LoadDir("testdata/ruleset")
	b, _ := LoadDir("testdata/ruleset")
	if a.Revision != b.Revision || !strings.HasPrefix(a.Revision, "rs-") {
		t.Fatal("revision must be deterministic")
	}
	e := New(a)
	if e.Use(b) != a || e.RuleSet() != b {
		t.Fatal("swap")
	}
}

func TestInvalidRuleSetRejected(t *testing.T) {
	dir := t.TempDir()
	schema, _ := os.ReadFile("testdata/ruleset/schema.cedarschema")
	_ = os.WriteFile(dir+"/schema.cedarschema", schema, 0o600)
	_ = os.WriteFile(dir+"/bad.cedar", []byte(`permit(principal, action == Action::"get", resource is Post) when { resource.nonexistent == 1 };`), 0o600)
	if _, err := LoadDir(dir); err == nil {
		t.Fatal("a rule naming a field that cannot exist must fail to load")
	}
}

func BenchmarkEvaluate(b *testing.B) {
	e := engine(b)
	req := Request{Subject: ref("User::bob"), Action: "get", Resource: ref("Task::t1")}
	for b.Loop() {
		if _, err := e.Evaluate(context.Background(), req); err != nil {
			b.Fatal(err)
		}
	}
}

// A forbid that cannot be evaluated must not fail open.
func TestForbidThatErrorsDenies(t *testing.T) {
	dir := t.TempDir()
	write := func(name, src string) {
		if err := os.WriteFile(dir+"/"+name, []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("s.cedarschema", `
entity User;
entity Doc;
entity Ticket = { ok: Bool };
action get appliesTo { principal: [User], resource: [Doc], context: { ticket?: Ticket } };`)
	write("p.cedar", `
@id("allow") permit (principal, action, resource);
@id("need-ticket") forbid (principal, action, resource) unless { context has ticket && context.ticket.ok };`)
	rs, err := LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	e := New(rs)
	e.Loader = MapLoader{types.NewEntityUID("Ticket", "good"): {Attrs: map[string]any{"ok": true}}}
	for ticket, want := range map[string]bool{"good": true, "missing": false} {
		d, err := e.Evaluate(context.Background(), Request{
			Subject: Ref{Type: "User", ID: "u", Properties: map[string]any{}}, Action: "get",
			Resource: Ref{Type: "Doc", ID: "d", Properties: map[string]any{}},
			Context:  map[string]any{"ticket": ticket},
		})
		if err != nil {
			t.Fatal(err)
		}
		if d.Allow != want {
			t.Errorf("ticket %q: allow = %v, want %v (%v %v)", ticket, d.Allow, want, d.Reasons, d.Errors)
		}
	}
}
