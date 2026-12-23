// Package modelgw is the model gateway: the one egress from agents to model
// providers. Provider keys live here and nowhere else. It resolves a Model
// resource to a provider, enforces each agent's token budget per session,
// and emits a usage event per call. See docs/agents.md.
//
// The wire format is provider neutral, so an agent never names a provider
// and a Model can move from one provider to another as a new revision.
package modelgw

import "encoding/json"

// Part is one piece of message content.
type Part struct {
	// Type is text, image, tool_use or tool_result.
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
	// Image: base64 data and its media type.
	MediaType string `json:"mediaType,omitempty"`
	Data      string `json:"data,omitempty"`
	// Tool use and result.
	ID      string          `json:"id,omitempty"`
	Name    string          `json:"name,omitempty"`
	Input   json.RawMessage `json:"input,omitempty"`
	IsError bool            `json:"isError,omitempty"`
	// Signature is provider state the model must get back with this part
	// on later turns (Gemini thought signatures), base64. Opaque.
	Signature string `json:"signature,omitempty"`
}

// Part types.
const (
	Text       = "text"
	Image      = "image"
	ToolUse    = "tool_use"
	ToolResult = "tool_result"
)

// Message is one turn.
type Message struct {
	Role    string `json:"role"` // user or assistant
	Content []Part `json:"content"`
}

// Tool describes a tool the model may call. InputSchema is JSON Schema.
type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

// Request asks a model for the next turn.
type Request struct {
	// Model names a Model resource, not a provider model.
	Model    string    `json:"model"`
	System   string    `json:"system,omitempty"`
	Messages []Message `json:"messages"`
	Tools    []Tool    `json:"tools,omitempty"`
	// Session groups calls for budgeting; the agent runtime uses the
	// session id. Required.
	Session string `json:"session"`
	// Correlation is the correlation id of the event that started the
	// session; calls with the same one share the gateway's
	// CorrelationBudget. Optional.
	Correlation string `json:"correlation,omitempty"`
	// MaxTokens bounds this response, within the Model's own limit.
	MaxTokens int `json:"maxTokens,omitempty"`
	// Task, when set, is the swarm board task the session holds: the call
	// is also counted on that task's own line and refused past its cap.
	// The agent runtime sets it from the session's claim. Optional.
	Task *TaskRef `json:"task,omitempty"`
}

// TaskRef names one attempt at a swarm board task (issue #351).
type TaskRef struct {
	// Swarm is the Swarm's name; ID the task's board id.
	Swarm string `json:"swarm"`
	ID    string `json:"id"`
	// Attempt counts from 1; a rejected task reopened for another try
	// starts a new count.
	Attempt int `json:"attempt,omitempty"`
	// MaxTokens is the brief's own cap. The gateway applies the lower of
	// it and the swarm's spec.budget.taskTokens, so it can only tighten.
	MaxTokens int `json:"maxTokens,omitempty"`
}

// Usage counts tokens.
type Usage struct {
	InputTokens  int `json:"inputTokens"`
	OutputTokens int `json:"outputTokens"`
}

// Total is input plus output.
func (u Usage) Total() int { return u.InputTokens + u.OutputTokens }

// Response is the model's turn.
type Response struct {
	Content []Part `json:"content"`
	// StopReason: end_turn, tool_use, max_tokens or refusal.
	StopReason string `json:"stopReason"`
	Usage      Usage  `json:"usage"`
	// Model is the provider model that answered.
	Model string `json:"model"`
	// BudgetRemaining is what is left of the session's token budget.
	BudgetRemaining int `json:"budgetRemaining"`
	// TaskTokens is what the request's task has spent so far, this call
	// included. Zero without a task.
	TaskTokens int `json:"taskTokens,omitempty"`
}

// Stop reasons.
const (
	EndTurn   = "end_turn"
	StopTool  = "tool_use"
	MaxTokens = "max_tokens"
	Refusal   = "refusal"
)
