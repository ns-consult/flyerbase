package dataapi

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// formRest is a case of a create in one collection of an imported set of rules.
type formRest struct {
	coll string
	uid  string
	data map[string]any
	want bool
}

func formRestAsk(t *testing.T, imp formImported, cases []formRest) {
	t.Helper()
	for _, tc := range cases {
		if got := imp.ask(t, FirestoreCase{UID: tc.uid, Writes: []FirestoreWrite{{Op: "create", Path: tc.coll + "/1", Data: tc.data}}}); got != tc.want {
			t.Errorf("create in %s by %q with %q: got %v, want %v", tc.coll, tc.uid, tc.data, got, tc.want)
		}
	}
}

// TestFormWholeTextWithEarlyMatch checks patterns whose first or shortest match ends before
// the text does: the pattern matches as long as any way of reading it takes the whole text.
func TestFormWholeTextWithEarlyMatch(t *testing.T) {
	a := formRandTag(rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64())))
	b := a + "s"
	imp := formLoadRules(t,
		fmt.Sprintf("match /prefix/{id} { allow create: if request.resource.data.v.matches('%s|%s'); }", a, b),
		fmt.Sprintf("match /grouped/{id} { allow create: if request.resource.data.v.matches('^(%s|%s)$'); }", a, b),
		fmt.Sprintf("match /front/{id} { allow create: if request.resource.data.v.matches('(%s|%s)(://)?'); }", a, b),
		"match /lazyplus/{id} { allow create: if request.resource.data.v.matches('[a-z]+?'); }",
		"match /lazystar/{id} { allow create: if request.resource.data.v.matches('x[0-9]*?'); }",
		"match /lazycount/{id} { allow create: if request.resource.data.v.matches('[a-z]{2,4}?'); }",
		"match /ungreedy/{id} { allow create: if request.resource.data.v.matches('(?U)[a-z]+'); }",
		fmt.Sprintf("match /not/{id} { allow create: if !request.resource.data.v.matches('%s|%s'); }", a, b),
	)
	imp.requireTranslated(t)
	var cases []formRest
	add := func(coll string, want bool, vals ...string) {
		for _, v := range vals {
			cases = append(cases, formRest{coll, "alice", map[string]any{"v": v}, want})
		}
	}
	add("prefix", true, a, b)
	add("prefix", false, b+"s", "x"+a, "")
	add("grouped", true, a, b)
	add("grouped", false, b+"s", "x"+b)
	add("front", true, a, b, a+"://", b+"://")
	add("front", false, b+":/", b+"://x")
	add("lazyplus", true, "a", "abc")
	add("lazyplus", false, "", "abc1")
	add("lazystar", true, "x", "x123")
	add("lazystar", false, "x12y")
	add("lazycount", true, "ab", "abcd")
	add("lazycount", false, "a", "abcde")
	add("ungreedy", true, "a", "abc")
	add("ungreedy", false, "abc1")
	add("not", true, b+"s", "")
	add("not", false, a, b)
	formRestAsk(t, imp, cases)
}

// TestFormTrimComparedWithAnything checks trim() against the caller's id, a claim and other
// fields, on either side, and the trimmed length written the other way round.
func TestFormTrimComparedWithAnything(t *testing.T) {
	imp := formLoadRules(t,
		"match /uid/{id} { allow create: if request.resource.data.v.trim() == request.auth.uid; }",
		"match /uidfirst/{id} { allow create: if request.auth.uid == request.resource.data.v.trim(); }",
		"match /field/{id} { allow create: if request.resource.data.v.trim() == request.resource.data.w; }",
		"match /both/{id} { allow create: if request.resource.data.v.trim() == request.resource.data.w.trim(); }",
		"match /unlike/{id} { allow create: if request.resource.data.v.trim() != request.auth.uid; }",
		"match /textfirst/{id} { allow create: if 'ok' == request.resource.data.v.trim(); }",
		"match /self/{id} { allow create: if request.resource.data.v.trim() == request.resource.data.v; }",
		"match /zeroless/{id} { allow create: if 0 < request.resource.data.v.trim().size(); }",
		"match /atmost/{id} { allow create: if 3 >= request.resource.data.v.trim().size(); }",
		"match /notzero/{id} { allow create: if request.resource.data.v.trim().size() != 0; }",
		"match /zeronot/{id} { allow create: if 0 != request.resource.data.v.trim().size(); }",
		"match /two/{id} { allow create: if 2 == request.resource.data.v.trim().size(); }",
	)
	imp.requireTranslated(t)
	v := func(x any) map[string]any { return map[string]any{"v": x} }
	vw := func(x, w any) map[string]any { return map[string]any{"v": x, "w": w} }
	cases := []formRest{
		{"uid", "alice", v(" alice\n"), true},
		{"uid", "alice", v("alice"), true},
		{"uid", "alice", v(" bob "), false},
		{"uid", "alice", v("al ice"), false},
		{"uidfirst", "alice", v("\talice "), true},
		{"uidfirst", "alice", v("bob"), false},
		{"field", "alice", vw(" a b ", "a b"), true},
		{"field", "alice", vw(" a b ", " a b "), false},
		{"field", "alice", vw("a", "b"), false},
		{"both", "alice", vw(" a ", "a\t"), true},
		{"both", "alice", vw(" a ", "b"), false},
		{"unlike", "alice", v(" bob "), true},
		{"unlike", "alice", v(" alice "), false},
		{"textfirst", "alice", v(" ok "), true},
		{"textfirst", "alice", v(" no "), false},
		{"self", "alice", v("a b"), true},
		{"self", "alice", v("a b "), false},
		{"zeroless", "alice", v(" a "), true},
		{"zeroless", "alice", v(" \t "), false},
		{"atmost", "alice", v("  abc  "), true},
		{"atmost", "alice", v("abcd"), false},
		{"notzero", "alice", v(" a "), true},
		{"notzero", "alice", v("  "), false},
		{"zeronot", "alice", v(" a "), true},
		{"zeronot", "alice", v("  "), false},
		{"two", "alice", v(" ab "), true},
		{"two", "alice", v("abc"), false},
	}
	for _, coll := range []string{"uid", "uidfirst", "unlike", "textfirst", "self", "zeroless", "atmost", "notzero", "zeronot", "two"} {
		cases = append(cases, formRest{coll, "alice", v(int64(7)), false}, formRest{coll, "alice", v(nil), false}, formRest{coll, "alice", map[string]any{}, false})
	}
	formRestAsk(t, imp, cases)
}

// TestFormTrimOfNamesAndClaims checks trim() of a stored document's own id, and of claims
// and a parent's name in the rules of a list.
func TestFormTrimOfNamesAndClaims(t *testing.T) {
	const doc = "resid/abcd"
	docs := map[string]map[string]any{doc: {"v": int64(1)}, "resid/ab": {"v": int64(1)}}
	for _, tc := range []struct{ cond, name string }{
		{"resource.id.trim().size() == 4", "its length"},
		{"resource.id.trim() == 'abcd'", "its text"},
		{"resource.id.trim().matches('[a-d]{3,5}')", "its form"},
	} {
		imp := formLoadRules(t, "match /resid/{id} { allow get, update: if "+tc.cond+"; }")
		imp.requireTranslated(t)
		for path, want := range map[string]bool{doc: true, "resid/ab": false} {
			if got := imp.ask(t, FirestoreCase{UID: "alice", Documents: docs, Get: path}); got != want {
				t.Errorf("get %s by %s: got %v, want %v", path, tc.name, got, want)
			}
			update := []FirestoreWrite{{Op: "update", Path: path, Data: map[string]any{"v": int64(2)}}}
			if got := imp.ask(t, FirestoreCase{UID: "alice", Documents: docs, Writes: update}); got != want {
				t.Errorf("update %s by %s: got %v, want %v", path, tc.name, got, want)
			}
		}
	}

	imp := formLoadRules(t,
		"match /claim/{id} { allow list: if request.auth.token.team.trim() == 'red'; }",
		"match /claimsize/{id} { allow list: if request.auth.token.team.trim().size() > 2; }",
		"match /nested/{id} { allow list: if request.auth.token.org.unit.trim().matches('[a-z]{3}'); }",
		"match /orgs/{org}/bysize/{id} { allow list: if org.trim().size() == 4; }",
		"match /orgs/{org}/byclaim/{id} { allow list: if request.auth.token.team.trim() == org.trim(); }",
	)
	imp.requireTranslated(t)
	_, js := testenv.NATS(t)
	l := &commitlog.Log{JS: js, Scope: scope}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if err := l.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	var last rules.Plan
	api := &API{Log: l, Source: "//test/form-rest", TrustPayloadHeader: true, Rules: formPlanRecorder{Engine: rules.New(imp.rs), last: &last}, Firestore: imp.m}
	srv := httptest.NewServer(api.Handler())
	t.Cleanup(srv.Close)

	team := func(x any) *Claims { return &Claims{Sub: "u1", Custom: map[string]any{"team": x}} }
	unit := func(x any) *Claims {
		return &Claims{Sub: "u1", Custom: map[string]any{"org": map[string]any{"unit": x}}}
	}
	for _, tc := range []struct {
		coll string
		who  *Claims
		want rules.PlanOutcome
	}{
		{"claim", team(" red "), rules.PlanAllowAll},
		{"claim", team("blue"), rules.PlanDenyAll},
		{"claim", team(int64(7)), rules.PlanDenyAll},
		{"claim", &Claims{Sub: "u1"}, rules.PlanDenyAll},
		{"claimsize", team(" red "), rules.PlanAllowAll},
		{"claimsize", team(" re "), rules.PlanDenyAll},
		{"nested", unit("\tabc "), rules.PlanAllowAll},
		{"nested", unit("abcd"), rules.PlanDenyAll},
		{"orgs/acme/bysize", team("x"), rules.PlanAllowAll},
		{"orgs/acmes/bysize", team("x"), rules.PlanDenyAll},
		{"orgs/acme/byclaim", team(" acme "), rules.PlanAllowAll},
		{"orgs/acme/byclaim", team("other"), rules.PlanDenyAll},
	} {
		last = rules.Plan{}
		status, body := formHTTPJSON(t, srv.URL, tc.who, http.MethodPost, "/v1/query", map[string]any{"collection": tc.coll, "limit": 5})
		if status != http.StatusForbidden {
			t.Fatalf("list %s by %v: unexpected status %d (%s)", tc.coll, tc.who.Custom, status, body)
		}
		if last.Outcome != tc.want {
			t.Errorf("list %s by %v: got plan %q, want %q", tc.coll, tc.who.Custom, last.Outcome, tc.want)
		}
	}
}
