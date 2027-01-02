package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/event"
)

// An agent can write a time as a time, in whatever zone it has it.
func TestDataWritesNameTypes(t *testing.T) {
	var sent []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		sent = append(sent, r.Method+" "+r.URL.Path+" "+string(b))
		if strings.Contains(string(b), "taken") {
			w.WriteHeader(http.StatusConflict)
			return
		}
		_, _ = io.WriteString(w, `{"transactionId":"t","writes":[{"path":"events/e1","version":7}]}`)
	}))
	defer srv.Close()
	tr, _ := event.New(event.DocumentCreated, "databases/default/documents/events/e1", event.Origin{Source: "//test"}, nil)
	env := Env{DataURL: srv.URL, Session: &Session{ID: "s", Trigger: tr}}
	g := v1alpha1.ToolGrant{Collections: []string{"events"}, Set: map[string]string{"by": "agent"}}
	sh, err := compileShape(g)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	id := DocID("s", "call")

	out, err := dataCreate(g, sh).Run(ctx, env, "call", json.RawMessage(`{"collection":"events","data":{"at":"2026-05-01T12:00:00+02:00"},"types":{"at":"timestamp"}}`))
	if m, _ := out.(map[string]any); err != nil || m["version"] != 7.0 {
		t.Fatalf("create: %v %v", out, err)
	}
	if want := `POST /v1/batch {"writes":[{"data":{"at":"2026-05-01T10:00:00.000000Z","by":"agent"},"op":"create","path":"events/` + id + `","types":{"at":"timestamp"}}]}`; sent[0] != want {
		t.Errorf("create sent\n%s, want\n%s", sent[0], want)
	}
	out, err = dataCreate(g, sh).Run(ctx, env, "call", json.RawMessage(`{"collection":"events","data":{"at":"taken"},"types":{"at":"bytes"}}`))
	if m, _ := out.(map[string]any); err != nil || m["note"] != "already created" {
		t.Errorf("create again: %v %v", out, err)
	}
	if _, err = dataUpdate(g, sh).Run(ctx, env, "", json.RawMessage(`{"path":"events/e1","fields":{"at":"2026-05-01T10:00:00Z"},"types":{"at":"timestamp"}}`)); err != nil {
		t.Fatal(err)
	}
	if want := `POST /v1/batch {"writes":[{"data":{"at":"2026-05-01T10:00:00.000000Z","by":"agent"},"op":"update","path":"events/e1","types":{"at":"timestamp"},"updateMask":["at","by"]}]}`; sent[2] != want {
		t.Errorf("update sent\n%s, want\n%s", sent[2], want)
	}
	for _, tool := range []Tool{dataCreate(g, sh), dataUpdate(g, sh)} {
		if _, err := tool.Run(ctx, env, "x", json.RawMessage(`{"collection":"events","path":"events/e1","data":{},"fields":{},"types":{"by":"reference"}}`)); err == nil || len(sent) != 3 {
			t.Errorf("%s: a type for a field that the platform sets: %v", tool.Def.Name, err)
		}
	}
}
