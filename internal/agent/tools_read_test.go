package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/event"
)

// The data read tools read strongly: an agent is usually handed a document
// by an event a moment ago, and an eventual read could miss it.
func TestDataReadsAreStrong(t *testing.T) {
	var mu sync.Mutex
	var uris []string
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(b, &body)
		mu.Lock()
		uris = append(uris, r.URL.RequestURI())
		bodies = append(bodies, body)
		mu.Unlock()
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	tr, _ := event.New(event.DocumentCreated, "databases/default/documents/events/e1", event.Origin{Source: "//test"}, nil)
	env := Env{DataURL: srv.URL, Session: &Session{ID: "s", Trigger: tr}}
	g := v1alpha1.ToolGrant{Collections: []string{"events"}}
	ctx := context.Background()

	if _, err := dataGet(g).Run(ctx, env, "", json.RawMessage(`{"path":"events/e1"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := dataQuery(g).Run(ctx, env, "", json.RawMessage(`{"collection":"events","consistency":"eventual"}`)); err != nil {
		t.Fatal(err)
	}
	if uris[0] != "/v1/documents/events/e1?consistency=strong" {
		t.Errorf("get sent %s", uris[0])
	}
	if uris[1] != "/v1/query" || bodies[1]["consistency"] != "strong" || bodies[1]["collection"] != "events" {
		t.Errorf("query sent %s %v", uris[1], bodies[1])
	}
}
