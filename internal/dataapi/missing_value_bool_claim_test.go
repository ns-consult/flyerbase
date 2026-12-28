package dataapi

import (
	"net/http"
	"testing"

	"github.com/ns-consult/flyerbase/internal/rules"
)

// A claim used as a boolean elsewhere and also returned by a conditional helper
// compared with null must still refuse guests, callers without the claim, and
// callers whose claim is null wherever Firestore refuses them, whether the
// import translates the rule or reports it.
func TestMissingValueBoolClaimComparedWithNull(t *testing.T) {
	d := newMissingValueDocs(t)
	d.use(
		"function boss() { return request.auth != null ? request.auth.token.boss : null; }",
		"function bossRev() { return request.auth == null ? null : request.auth.token.boss; }",
		"match /admins/{id} { allow list, create: if request.auth != null && request.auth.token.boss; }",
		"match /notNull/{id} { allow list, create: if boss() != null; }",
		"match /nullNot/{id} { allow list, create: if null != boss(); }",
		"match /notEqNull/{id} { allow list, create: if !(boss() == null); }",
		"match /revNotNull/{id} { allow list, create: if bossRev() != null; }",
		"match /eqNull/{id} { allow list, create: if boss() == null; }",
	)

	guest := (*Claims)(nil)
	without := &Claims{Sub: "u-without"}
	withNull := &Claims{Sub: "u-null", Custom: map[string]any{"boss": nil}}
	withTrue := &Claims{Sub: "u-true", Custom: map[string]any{"boss": true}}
	withFalse := &Claims{Sub: "u-false", Custom: map[string]any{"boss": false}}

	type callerCase struct {
		what       string
		who        *Claims
		mustRefuse bool
	}

	checkCreate := func(coll string, cases []callerCase) {
		t.Helper()
		for _, c := range cases {
			allowed := d.may(c.who, "create", coll+"/"+d.id(), map[string]any{"v": 1}, true)
			if c.mustRefuse && allowed {
				t.Errorf("create %s by %s: allowed, want refused", coll, c.what)
			}
		}
	}

	last := &rules.Plan{}
	checkList := func(coll string, cases []callerCase) {
		t.Helper()
		orig := d.api.Rules
		d.api.Rules = missingValuePlans{d.eng, last}
		defer func() { d.api.Rules = orig }()
		for _, c := range cases {
			*last = rules.Plan{}
			status, said := d.send(c.who, http.MethodPost, "/v1/query", map[string]any{"collection": coll, "limit": 5})
			if status != http.StatusForbidden && status != http.StatusBadRequest {
				t.Fatalf("list %s by %s: unexpected status %d %s", coll, c.what, status, said)
			}
			allowed := last.Outcome == rules.PlanAllowAll || last.Outcome == rules.PlanConditional
			if c.mustRefuse && allowed {
				t.Errorf("list %s by %s: query plan outcome %q, want refused", coll, c.what, last.Outcome)
			}
		}
	}

	notNullCases := []callerCase{
		{"guest", guest, true},
		{"user without boss claim", without, true},
		{"user with boss=null", withNull, true},
		{"user with boss=true", withTrue, false},
		{"user with boss=false", withFalse, false},
	}
	for _, coll := range []string{"notNull", "nullNot", "notEqNull", "revNotNull"} {
		checkCreate(coll, notNullCases)
		checkList(coll, notNullCases)
	}

	eqNullCases := []callerCase{
		{"guest", guest, false},
		{"user without boss claim", without, true},
		{"user with boss=null", withNull, false},
		{"user with boss=true", withTrue, false},
		{"user with boss=false", withFalse, false},
	}
	checkCreate("eqNull", eqNullCases)
	checkList("eqNull", eqNullCases)
}
