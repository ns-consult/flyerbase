package dataapi

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// A match on one document covers that document. A team's forbid for
// workloads must still hold there, including when the workload counts the
// collection that also holds unmatched siblings.
const literalMatchRules = `rules_version = '2';
service cloud.firestore {
  match /databases/{database}/documents {
    match /posts/special {
      allow read, write: if true;
    }
  }
}
`

func literalMatchAPI(t *testing.T, own string) *API {
	t.Helper()
	_, js := testenv.NATS(t)
	l := &commitlog.Log{JS: js, Scope: scope}
	if err := l.Ensure(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	res, err := firestore.Translate(literalMatchRules, firestore.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		t.Fatal(err)
	}
	if own != "" {
		if err := os.WriteFile(filepath.Join(dir, "own.cedar"), []byte(own), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	m, err := firestore.LoadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	return &API{Log: l, Rules: rules.New(rs), Firestore: m, Source: "//test/literal-match", AllowUnindexed: true}
}

func TestWorkloadCountHonorsForbidOnCoveredSibling(t *testing.T) {
	ctx := t.Context()
	w := Principal{AuthType: event.AuthWorkload, ID: "srv"}
	user := Principal{AuthType: event.AuthUser, ID: "alice", UID: "alice"}

	open := literalMatchAPI(t, "")
	if _, err := open.Create(ctx, w, "posts/other", map[string]any{"n": 1}, ""); err != nil {
		t.Fatalf("a workload creates unmatched posts/other: %v", err)
	}
	if _, err := open.Create(ctx, user, "posts/other2", map[string]any{"n": 1}, ""); !errors.Is(err, ErrDenied) {
		t.Errorf("a user creates unmatched posts/other2: got %v, want denied", err)
	}

	var typ string
	for _, ti := range open.Firestore.Types {
		if ti.Template == "posts/special" {
			typ = ti.Name
		}
	}
	if typ == "" {
		t.Fatal("posts/special has no type")
	}
	a := literalMatchAPI(t, `forbid (principal is Workload, action, resource is `+typ+`);`+"\n")
	if _, err := a.Create(ctx, w, "posts/special", map[string]any{"n": 1}, ""); !errors.Is(err, ErrDenied) {
		t.Errorf("a workload creates posts/special past the prohibition: %v", err)
	}
	if _, ok, err := a.Allowed(ctx, w, "list", "posts/special", map[string]any{"n": 1}, nil); err != nil || ok {
		t.Errorf("a workload lists posts/special past the prohibition: ok=%v err=%v", ok, err)
	}
	pl, ok := a.Rules.(Planner)
	if !ok {
		t.Fatal("the rules can't plan")
	}
	rf, err := a.planFilter(ctx, pl, w, "posts", 0)
	if err == nil && rf.pred == nil && len(rf.omitted) == 0 {
		t.Fatalf("a workload counts posts with no restriction, so posts/special is counted past the prohibition: %+v", rf)
	}
}
