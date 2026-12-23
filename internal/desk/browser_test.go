package desk

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/dataapi"
)

// A browser page calls the desk's tools as plain JSON-RPC POSTs, with no
// MCP session: the lock queue page does (internal/deskui).
func TestBrowserToolCall(t *testing.T) {
	w := queueWorld(t)
	url := w.mcpURL()
	post := func(body string) map[string]any {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		b, _ := json.Marshal(caller.Claims{Sub: "olivia"})
		req.Header.Set(dataapi.PayloadHeader, base64.RawURLEncoding.EncodeToString(b))
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		raw, _ := io.ReadAll(res.Body)
		if res.StatusCode != http.StatusOK || res.Header.Get("Content-Type") != "application/json" {
			t.Fatalf("status %d %s: %s", res.StatusCode, res.Header.Get("Content-Type"), raw)
		}
		var out map[string]any
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("%v: %s", err, raw)
		}
		return out
	}
	list := post(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`)
	if !strings.Contains(mustJSON(t, list), `"desk_confirm"`) {
		t.Fatalf("a person's tools/list has no desk_confirm: %v", list)
	}
	got := post(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"desk_locks","arguments":{"problem":"p1"}}}`)
	res, _ := got["result"].(map[string]any)
	q, _ := res["structuredContent"].(map[string]any)
	if cards, _ := q["cards"].([]any); len(cards) != 4 {
		t.Fatalf("queue over plain JSON-RPC: %v", got)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
