package firestore_test

import (
	"testing"

	"github.com/ns-consult/flyerbase/internal/rules/firestore"
)

// A document reference and a timestamp are stored as strings with a type
// annotation. Neither can participate in a text join, even under !exists.
func TestNextDocJoinedPathTypes(t *testing.T) {
	env := newNextDocEnv(t, false,
		`match /notes/{id} {`,
		`  allow get: if !exists(/databases/$(database)/documents/holds/$(request.auth.uid + '_' + resource.data.team));`,
		`  allow create: if !exists(/databases/$(database)/documents/holds/$(request.auth.uid + '_' + request.resource.data.team));`,
		`}`)
	for _, tc := range []struct{ kind, value string }{
		{"timestamp", "2026-07-01T00:00:00.000000Z"},
		{"reference", "teams/red"},
	} {
		for _, action := range []string{"get", "create"} {
			t.Run(action+"/"+tc.kind, func(t *testing.T) {
				op := firestore.Op{Path: "notes/n", UID: "reader"}
				doc := map[string]any{"team": tc.value}
				if action == "get" {
					op.Old = doc
				} else {
					op.Next = doc
				}
				if !env.evalOp(action, op) {
					t.Fatal("plain text with no matching hold should allow")
				}
				kinds := map[string]string{"team": tc.kind}
				if action == "get" {
					op.OldTypes = kinds
				} else {
					op.NextTypes = kinds
				}
				if env.evalOp(action, op) {
					t.Errorf("%s allowed with %s in a text join, want deny", action, tc.kind)
				}
			})
		}
	}
}
