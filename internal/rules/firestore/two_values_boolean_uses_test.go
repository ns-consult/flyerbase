package firestore

import "testing"

// A missing x produces no boolean. Neither a null check nor membership
// in a list of booleans can turn that error into an allowed read.
func TestTwoValuesBooleanUses(t *testing.T) {
	const pick = "(resource.data.on ? (resource.data.x == 5) : false)"
	missing := map[string]any{"on": true}
	yes := map[string]any{"on": true, "x": int64(5)}
	no := map[string]any{"on": true, "x": int64(6)}
	other := map[string]any{"on": false}
	undecided := map[string]any{"x": int64(5)}
	readable := []twoValuesMoreDoc{{missing, false}, {yes, true}, {no, true}, {other, true}, {undecided, false}}
	isFalse := []twoValuesMoreDoc{{missing, false}, {yes, false}, {no, true}, {other, true}, {undecided, false}}
	twoValuesMoreCheck(t, user("alice", nil), nil, []twoValuesMoreCase{
		{name: "chosen text", cond: "(resource.data.on ? 'yes' : 'no') == 'yes'", docs: []twoValuesMoreDoc{{missing, true}, {other, false}}},
		{name: "not null", cond: pick + " != null", docs: readable, mayBeReported: true},
		{name: "negated null", cond: "!(" + pick + " == null)", docs: readable, mayBeReported: true},
		{name: "in false list", cond: pick + " in [false]", docs: isFalse, mayBeReported: true},
		{name: "negated membership", cond: "!(" + pick + " in [true])", docs: isFalse, mayBeReported: true},
	})
}
