package modelgw

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/anthropics/anthropic-sdk-go/v2/option"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
)

// answer is a streamed answer with thinking, text and two tool calls, one
// of them without input.
var answer = []string{
	`{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-6","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":25,"output_tokens":1}}}`,
	`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`,
	`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"hm"}}`,
	`{"type":"content_block_stop","index":0}`,
	`{"type":"ping"}`,
	`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
	`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"Look"}}`,
	`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"ing <it> up"}}`,
	`{"type":"content_block_stop","index":1}`,
	`{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_1","name":"get","input":{}}}`,
	`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"path\": \"ev"}}`,
	`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"ents/1\"}"}}`,
	`{"type":"content_block_stop","index":2}`,
	`{"type":"content_block_start","index":3,"content_block":{"type":"tool_use","id":"toolu_2","name":"list","input":{}}}`,
	`{"type":"content_block_stop","index":3}`,
	`{"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":89}}`,
	`{"type":"message_stop"}`,
}

// claude returns a provider whose API answers with events, and where the
// body of its last request will be.
func claude(t *testing.T, events []string) (*Anthropic, *map[string]any) {
	t.Helper()
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, e := range events {
			var ev struct{ Type string }
			_ = json.Unmarshal([]byte(e), &ev)
			_, _ = io.WriteString(w, "event: "+ev.Type+"\ndata: "+e+"\n\n")
		}
	}))
	t.Cleanup(srv.Close)
	return NewAnthropic(option.WithBaseURL(srv.URL), option.WithAPIKey("test"), option.WithMaxRetries(0)), &body
}

var ask = Request{Messages: []Message{{Role: "user", Content: []Part{{Type: Text, Text: "hi"}}}}}

func TestAnthropicLongAnswer(t *testing.T) {
	t.Parallel()
	a, body := claude(t, answer)
	got, err := a.Complete(t.Context(), v1alpha1.ModelSpec{Model: "claude-opus-5-6", MaxTokens: 48000}, ask)
	if err != nil {
		t.Fatal(err)
	}
	want := Response{StopReason: "tool_use", Model: "claude-opus-5-6", Usage: Usage{InputTokens: 25, OutputTokens: 89}, Content: []Part{
		{Type: Text, Text: "Looking <it> up"},
		{Type: ToolUse, ID: "toolu_1", Name: "get", Input: json.RawMessage(`{"path": "events/1"}`)},
		{Type: ToolUse, ID: "toolu_2", Name: "list", Input: json.RawMessage(`{}`)},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
	if (*body)["max_tokens"] != 48000.0 || (*body)["stream"] != true {
		t.Errorf("sent max_tokens %v, stream %v", (*body)["max_tokens"], (*body)["stream"])
	}
}

// Wherever the stream ends early, the caller gets an error and no answer.
func TestAnthropicBrokenOff(t *testing.T) {
	t.Parallel()
	for n := range answer {
		a, _ := claude(t, answer[:n])
		got, err := a.Complete(t.Context(), v1alpha1.ModelSpec{Model: "claude-opus-5-6"}, ask)
		if !errors.Is(err, io.ErrUnexpectedEOF) || !reflect.DeepEqual(got, Response{}) {
			t.Errorf("after %d events: %+v, %v", n, got, err)
		}
	}
	a, _ := claude(t, append(append([]string{}, answer[:8]...), `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`))
	got, err := a.Complete(t.Context(), v1alpha1.ModelSpec{Model: "claude-opus-5-6"}, ask)
	if err == nil || !strings.Contains(err.Error(), "Overloaded") || !reflect.DeepEqual(got, Response{}) {
		t.Errorf("an error in the stream: %+v, %v", got, err)
	}
}
