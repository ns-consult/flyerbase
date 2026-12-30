package firestore

import "testing"

// An unreadable comparison produces no boolean. Knowing that a boolean
// would differ from a string does not make the comparison readable.
func TestTwoValuesUnreadableBooleanAgainstText(t *testing.T) {
	const pick = "(resource.data.on ? (resource.data.x == 5) : 'off')"
	cases := []twoValuesMoreDoc{
		{map[string]any{"on": true}, false},
		{map[string]any{"on": true, "x": int64(5)}, true},
		{map[string]any{"on": true, "x": int64(6)}, true},
		{map[string]any{"on": false}, false},
		{map[string]any{"x": int64(5)}, false},
	}
	twoValuesMoreCheck(t, user("alice", nil), nil, []twoValuesMoreCase{
		{name: "mixed choice", cond: "(resource.data.on ? true : 'off') != 'off'", docs: []twoValuesMoreDoc{
			{map[string]any{"on": true}, true},
			{map[string]any{"on": false}, false},
		}},
		{name: "picked inequality", cond: pick + " != 'off'", docs: cases, mayBeReported: true},
		{name: "negated equality", cond: "!(" + pick + " == 'off')", docs: cases, mayBeReported: true},
	})
}
