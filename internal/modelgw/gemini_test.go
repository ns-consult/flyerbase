package modelgw

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"google.golang.org/genai"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
)

// fakeGemini answers like the Gemini API's generateContent: turn one calls
// a tool with a thought signature (and an empty call id, as Gemini may),
// turn two finishes. It keeps every request body.
func fakeGemini(t *testing.T) (*Gemini, func() []map[string]any) {
	var mu sync.Mutex
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/models/gemini-test:generateContent") {
			http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
			return
		}
		b, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(b, &body)
		mu.Lock()
		bodies = append(bodies, body)
		turn := len(body["contents"].([]any))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		sig := base64.StdEncoding.EncodeToString([]byte("sig-1"))
		if turn == 1 {
			_, _ = io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[
				{"text":"thinking about it","thought":true,"thoughtSignature":"`+sig+`"},
				{"functionCall":{"name":"data_create","args":{"collection":"events","data":{"title":"Jazz"}}}}]},
				"finishReason":"STOP"}],
				"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":20,"thoughtsTokenCount":30},
				"modelVersion":"gemini-test-001"}`)
			return
		}
		_, _ = io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"Recorded."}]},"finishReason":"STOP"}],
			"usageMetadata":{"promptTokenCount":150,"candidatesTokenCount":5}}`)
	}))
	t.Cleanup(srv.Close)
	g := &Gemini{Config: genai.ClientConfig{Backend: genai.BackendGeminiAPI, APIKey: "test",
		HTTPOptions: genai.HTTPOptions{BaseURL: srv.URL + "/"}}}
	return g, func() []map[string]any { mu.Lock(); defer mu.Unlock(); return bodies }
}

func TestGeminiToolLoop(t *testing.T) {
	g, bodies := fakeGemini(t)
	ctx := context.Background()
	m := v1alpha1.ModelSpec{Provider: "gemini", Model: "gemini-test", MaxTokens: 4000, Effort: "medium"}
	img := base64.StdEncoding.EncodeToString([]byte("png-bytes"))
	req := Request{
		System: "Extract the event.", Session: "s1",
		Tools: []Tool{{Name: "data_create", Description: "Create a document",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"collection":{"type":"string"}},"required":["collection"]}`)}},
		Messages: []Message{{Role: "user", Content: []Part{{Type: Text, Text: "A flyer"}, {Type: Image, MediaType: "image/png", Data: img}}}},
	}
	res, err := g.Complete(ctx, m, req)
	if err != nil {
		t.Fatal(err)
	}
	if res.StopReason != StopTool || len(res.Content) != 1 || res.Model != "gemini-test-001" {
		t.Fatalf("%+v", res)
	}
	call := res.Content[0]
	if call.Type != ToolUse || call.Name != "data_create" || call.ID == "" || call.Signature == "" ||
		string(call.Input) != `{"collection":"events","data":{"title":"Jazz"}}` {
		t.Fatalf("call: %+v", call)
	}
	if res.Usage.InputTokens != 100 || res.Usage.OutputTokens != 50 {
		t.Fatalf("usage: %+v", res.Usage)
	}
	// The call id is stable for the same turn, so a retried turn writes once.
	again, _ := g.Complete(ctx, m, req)
	if again.Content[0].ID != call.ID {
		t.Fatalf("call id changed: %s, %s", call.ID, again.Content[0].ID)
	}

	req.Messages = append(req.Messages,
		Message{Role: "assistant", Content: res.Content},
		Message{Role: "user", Content: []Part{{Type: ToolResult, ID: call.ID, Text: `{"path":"events/e1"}`}}})
	res, err = g.Complete(ctx, m, req)
	if err != nil || res.StopReason != EndTurn || res.Content[0].Text != "Recorded." {
		t.Fatalf("%+v %v", res, err)
	}

	first, last := bodies()[0], bodies()[2]
	if first["systemInstruction"] == nil {
		t.Error("system prompt not sent")
	}
	gc := first["generationConfig"].(map[string]any)
	if gc["maxOutputTokens"].(float64) != 4000 || gc["thinkingConfig"].(map[string]any)["thinkingLevel"] != "MEDIUM" {
		t.Errorf("generation config: %v", gc)
	}
	if !strings.Contains(mustJSON(first["tools"]), `"parametersJsonSchema"`) {
		t.Errorf("tools: %s", mustJSON(first["tools"]))
	}
	if !strings.Contains(mustJSON(first["contents"]), `"inlineData"`) {
		t.Error("image not sent")
	}
	turns := last["contents"].([]any)
	modelTurn := mustJSON(turns[1])
	if !strings.Contains(modelTurn, `"thoughtSignature":"`+base64.StdEncoding.EncodeToString([]byte("sig-1"))+`"`) {
		t.Errorf("thought signature not returned: %s", modelTurn)
	}
	if strings.Contains(modelTurn, localCallPrefix) {
		t.Errorf("a local call id was sent as Gemini's: %s", modelTurn)
	}
	resp := mustJSON(turns[2])
	if !strings.Contains(resp, `"functionResponse"`) || !strings.Contains(resp, `"name":"data_create"`) ||
		!strings.Contains(resp, `"output":{"path":"events/e1"}`) {
		t.Errorf("function response: %s", resp)
	}
}

func TestGeminiRefusalAndLimits(t *testing.T) {
	m := v1alpha1.ModelSpec{Model: "gemini-test"}
	blocked := &genai.GenerateContentResponse{PromptFeedback: &genai.GenerateContentResponsePromptFeedback{BlockReason: "SAFETY"}}
	if r := geminiResponse(m, Request{}, blocked); r.StopReason != Refusal {
		t.Fatalf("blocked prompt: %+v", r)
	}
	safety := &genai.GenerateContentResponse{Candidates: []*genai.Candidate{{
		Content: &genai.Content{Parts: []*genai.Part{}}, FinishReason: genai.FinishReasonSafety}}}
	if r := geminiResponse(m, Request{}, safety); r.StopReason != Refusal {
		t.Fatalf("safety: %+v", r)
	}
	long := &genai.GenerateContentResponse{Candidates: []*genai.Candidate{{
		Content: &genai.Content{Parts: []*genai.Part{{Text: "and so"}}}, FinishReason: genai.FinishReasonMaxTokens}}}
	if r := geminiResponse(m, Request{}, long); r.StopReason != MaxTokens {
		t.Fatalf("max tokens: %+v", r)
	}
	if _, _, err := geminiRequest(v1alpha1.ModelSpec{Effort: "extreme"}, Request{}); err == nil {
		t.Fatal("unknown effort must fail")
	}
}

func TestNewGeminiBackends(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")
	if _, err := NewGemini("", ""); err == nil {
		t.Fatal("no backend must fail")
	}
	g, err := NewGemini("flyer-base", "")
	if err != nil || g.Config.Backend != genai.BackendVertexAI || g.Config.Location != "global" {
		t.Fatalf("%+v %v", g, err)
	}
	t.Setenv("GEMINI_API_KEY", "k")
	if g, err := NewGemini("", ""); err != nil || g.Config.Backend != genai.BackendGeminiAPI {
		t.Fatalf("%+v %v", g, err)
	}
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
