package dataapi

import (
	"errors"
	"fmt"
	"testing"

	"github.com/ns-consult/flyerbase/internal/rules"
)

// TestFindKeyOfMapListQueriesBesideStaticMember verifies that list queries
// under !(literal in field) when field is also accessed via static member
// access (in the same rule or a sibling rule, top-level or nested, including
// dotted keys) either refuse or produce a filter that never admits forbidden
// documents where the key is present with null or another non-string value.
func TestFindKeyOfMapListQueriesBesideStaticMember(t *testing.T) {
	t.Parallel()

	uid := findKeyOfMapID("u")
	banned := findKeyOfMapID("ban")
	dotKey := findKeyOfMapID("a") + "." + findKeyOfMapID("b")
	owner := findKeyOfMapID("own")
	bob := findKeyOfMapID("bob")
	other := findKeyOfMapID("other")
	mField := findKeyOfMapID("m")
	nest := findKeyOfMapID("n")
	baseColl := findKeyOfMapID("lqr")

	type docCase struct {
		name string
		doc  map[string]any
		want bool
	}

	type ruleCase struct {
		name string
		coll string
		body string
		docs []docCase
	}

	cases := []ruleCase{
		{
			name: "and_static_member",
			coll: baseColl + "_and",
			body: fmt.Sprintf(`    match /%s_and/{id} {
      allow read: if !('%s' in resource.data.%s) && resource.data.%s.%s == '%s';
    }`, baseColl, banned, mField, mField, owner, bob),
			docs: []docCase{
				{"allowed_absent", map[string]any{mField: map[string]any{owner: bob}}, true},
				{"forbidden_str_val", map[string]any{mField: map[string]any{owner: bob, banned: "yes"}}, false},
				{"forbidden_null_val", map[string]any{mField: map[string]any{owner: bob, banned: nil}}, false},
				{"forbidden_int_val", map[string]any{mField: map[string]any{owner: bob, banned: int64(1)}}, false},
				{"forbidden_bool_val", map[string]any{mField: map[string]any{owner: bob, banned: true}}, false},
				{"forbidden_list_val", map[string]any{mField: map[string]any{owner: bob, banned: []any{"x"}}}, false},
				{"forbidden_map_val", map[string]any{mField: map[string]any{owner: bob, banned: map[string]any{"k": "v"}}}, false},
				{"forbidden_wrong_owner", map[string]any{mField: map[string]any{owner: other}}, false},
				{"forbidden_text_container", map[string]any{mField: other}, false},
			},
		},
		{
			name: "or_static_member",
			coll: baseColl + "_or",
			body: fmt.Sprintf(`    match /%s_or/{id} {
      allow read: if !('%s' in resource.data.%s) || resource.data.%s.%s == '%s';
    }`, baseColl, owner, mField, mField, owner, bob),
			docs: []docCase{
				{"allowed_absent", map[string]any{mField: map[string]any{other: "x"}}, true},
				{"allowed_matching_owner", map[string]any{mField: map[string]any{owner: bob}}, true},
				{"forbidden_wrong_str_owner", map[string]any{mField: map[string]any{owner: other}}, false},
				{"forbidden_null_owner", map[string]any{mField: map[string]any{owner: nil}}, false},
				{"forbidden_int_owner", map[string]any{mField: map[string]any{owner: int64(1)}}, false},
				{"forbidden_bool_owner", map[string]any{mField: map[string]any{owner: false}}, false},
				{"forbidden_text_container", map[string]any{mField: other}, false},
			},
		},
		{
			name: "sibling_static_member",
			coll: baseColl + "_sib",
			body: fmt.Sprintf(`    match /%s_sib/{id} {
      allow read: if !('%s' in resource.data.%s);
      allow update: if resource.data.%s.%s == '%s';
    }`, baseColl, banned, mField, mField, owner, bob),
			docs: []docCase{
				{"allowed_map_absent", map[string]any{mField: map[string]any{owner: other}}, true},
				{"allowed_list_absent", map[string]any{mField: []any{other}}, true},
				{"forbidden_null_val", map[string]any{mField: map[string]any{banned: nil}}, false},
				{"forbidden_int_val", map[string]any{mField: map[string]any{banned: int64(0)}}, false},
				{"forbidden_bool_val", map[string]any{mField: map[string]any{banned: false}}, false},
				{"forbidden_list_present", map[string]any{mField: []any{banned}}, false},
				{"forbidden_text_container", map[string]any{mField: other}, false},
			},
		},
		{
			name: "nested_and_static_member",
			coll: baseColl + "_nest",
			body: fmt.Sprintf(`    match /%s_nest/{id} {
      allow read: if !('%s' in resource.data.%s.%s) && resource.data.%s.%s.%s == '%s';
    }`, baseColl, banned, nest, mField, nest, mField, owner, bob),
			docs: []docCase{
				{"allowed_absent", map[string]any{nest: map[string]any{mField: map[string]any{owner: bob}}}, true},
				{"forbidden_null_val", map[string]any{nest: map[string]any{mField: map[string]any{owner: bob, banned: nil}}}, false},
				{"forbidden_int_val", map[string]any{nest: map[string]any{mField: map[string]any{owner: bob, banned: int64(7)}}}, false},
			},
		},
		{
			name: "dot_key_and_static_member",
			coll: baseColl + "_dot",
			body: fmt.Sprintf(`    match /%s_dot/{id} {
      allow read: if !('%s' in resource.data.%s) && resource.data.%s.%s == '%s';
    }`, baseColl, dotKey, mField, mField, owner, bob),
			docs: []docCase{
				{"allowed_absent", map[string]any{mField: map[string]any{owner: bob}}, true},
				{"forbidden_null_val", map[string]any{mField: map[string]any{owner: bob, dotKey: nil}}, false},
				{"forbidden_int_val", map[string]any{mField: map[string]any{owner: bob, dotKey: int64(1)}}, false},
			},
		},
	}

	for _, rc := range cases {
		t.Run(rc.name, func(t *testing.T) {
			env := findKeyOfMapLoad(t, rc.body)
			env.requireFull()

			pl, rf, planErr := env.plan(rc.coll, uid, nil, nil)
			if planErr != nil && !errors.Is(planErr, ErrDenied) {
				t.Fatalf("planFilter(%s): unexpected error %v", rc.coll, planErr)
			}

			for _, dc := range rc.docs {
				if got := env.decide("list", rc.coll+"/"+dc.name, uid, nil, nil, dc.doc, nil); got != dc.want {
					t.Errorf("decide(list, %s): got %v, want %v (doc=%v)", dc.name, got, dc.want, dc.doc)
				}
				if planErr == nil && !dc.want {
					admitted := false
					switch {
					case pl.Outcome == rules.PlanAllowAll || rf.pred == nil:
						admitted = true
					case pl.Outcome == rules.PlanConditional:
						for _, pm := range pl.Permits {
							if pm.Filter != nil && findKeyOfMapFilterMatches(t, pm.Filter, dc.doc) {
								admitted = true
								break
							}
						}
					}
					if admitted {
						t.Errorf("list plan leaked forbidden document %s (doc=%v, outcome=%v, pred=%v)",
							dc.name, dc.doc, pl.Outcome, rf.pred)
					}
				}
			}
		})
	}
}
