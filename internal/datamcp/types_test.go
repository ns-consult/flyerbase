package datamcp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// A write can name the types of its values, and answers as one without them does.
func TestWritesNameTypes(t *testing.T) {
	var sent string
	cs := connect(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		sent = r.Method + " " + r.URL.Path + " " + r.Header.Get("Authorization") + " " + string(b)
		_, _ = io.WriteString(w, `{"transactionId":"t","writes":[{"path":"events/e1","version":7}]}`)
	}), http.Header{"Authorization": {"Bearer good"}})
	at := map[string]any{"at": "2026-05-01T12:00:00+02:00"}
	types := map[string]any{"at": "timestamp"}
	for name, c := range map[string]struct {
		args map[string]any
		want string
	}{
		"data_create": {map[string]any{"collection": "events", "id": "e1", "data": at, "types": types}, `"op":"create","path":"events/e1","types":{"at":"timestamp"}}]}`},
		"data_update": {map[string]any{"path": "events/e1", "fields": at, "types": types}, `"op":"update","path":"events/e1","types":{"at":"timestamp"},"updateMask":["at"]}]}`},
	} {
		res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: c.args})
		if err != nil || res.IsError {
			t.Fatalf("%s: %+v %v", name, res, err)
		}
		if want := `POST /v1/batch Bearer good {"writes":[{"data":{"at":"2026-05-01T10:00:00.000000Z"},` + c.want; sent != want {
			t.Errorf("%s sent\n%s, want\n%s", name, sent, want)
		}
		if b, _ := json.Marshal(res.StructuredContent); string(b) != `{"path":"events/e1","version":7}` {
			t.Errorf("%s answered %s", name, b)
		}
	}
}
