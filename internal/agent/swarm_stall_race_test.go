package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/event"
)

// Reads may trail the log: right after a member's write, the board can
// still serve the task as it was. The setbacks of a goal stalled by that
// write must use the written state, not a stale read (TestSwarmStall
// failed this way in CI).
func TestSetbacksUseTheWrittenTask(t *testing.T) {
	stale := map[string]map[string]any{
		"a": {"status": BoardRejected, "verification": map[string]any{"verdict": BoardRejected, "findings": "wrong file"}},
		"d": {"status": BoardDone}, // the verifier just rejected it; this read is behind
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		_ = json.NewEncoder(w).Encode(map[string]any{"data": stale[id], "version": 1})
	}))
	defer srv.Close()
	b := board{sw: &v1alpha1.Swarm{Spec: v1alpha1.SwarmSpec{Board: v1alpha1.SwarmBoard{Collection: "boards"}}}}
	tr, err := event.New(event.DocumentCreated, "documents/inbox/x", event.Origin{Source: "//test", AuthType: event.AuthSystem}, nil)
	if err != nil {
		t.Fatal(err)
	}
	env := Env{DataURL: srv.URL, Session: &Session{ID: "s", Trigger: tr}}
	goal := map[string]any{"tasks": []any{"a", "d"}}
	written := map[string]any{"status": BoardRejected, "verification": map[string]any{"verdict": BoardRejected, "findings": "breaks b"}}
	got := b.setbacks(context.Background(), env, goal, "d", written)
	if len(got) != 2 || got[1]["id"] != "d" || got[1]["findings"] != "breaks b" {
		t.Fatalf("setbacks %v", got)
	}
}
