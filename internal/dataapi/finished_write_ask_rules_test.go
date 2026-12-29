package dataapi_test

import (
	"context"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
)

// TestFinishedWriteAskFirestoreRulesNoPanic checks that AskFirestoreRules
// (used by `flyerbase rules check-like-firestore` without a commit log) does
// not panic when evaluating an imported ruleset that uses existsAfter or
// getAfter.
func TestFinishedWriteAskFirestoreRulesNoPanic(t *testing.T) {
	res, err := firestore.Translate(`rules_version = '2';
service cloud.firestore {
  match /databases/{database}/documents {
    match /orders/{id} {
      allow get, create: if existsAfter(/databases/$(database)/documents/receipts/$(id))
        && getAfter(/databases/$(database)/documents/receipts/$(id)).data.order == id;
    }
    match /receipts/{id} {
      allow create: if true;
    }
  }
}`, firestore.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		t.Fatal(err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	now := time.Now()
	_ = dataapi.AskFirestoreRules(ctx, rs, res.Manifest, dataapi.FirestoreCase{
		UID:       "alice",
		Documents: map[string]map[string]any{"orders/o1": {"item": "hat"}, "receipts/o1": {"order": "o1"}},
		Get:       "orders/o1",
	}, now)
	_ = dataapi.AskFirestoreRules(ctx, rs, res.Manifest, dataapi.FirestoreCase{
		UID:       "alice",
		Documents: map[string]map[string]any{"receipts/o2": {"order": "o2"}},
		Writes: []dataapi.FirestoreWrite{
			{Op: "create", Path: "orders/o2", Data: map[string]any{"item": "hat"}},
		},
	}, now)
}
