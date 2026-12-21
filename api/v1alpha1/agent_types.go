package v1alpha1

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path"
	"regexp"
	"strings"

	"sigs.k8s.io/yaml"
)

// ObjectMeta is the subset of Kubernetes object metadata Flyerbase reads.
type ObjectMeta struct {
	Name      string            `json:"name"`
	Namespace string            `json:"namespace,omitempty"`
	Labels    map[string]string `json:"labels,omitempty"`
}

// TypeMeta is apiVersion and kind.
type TypeMeta struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
}

// Agent is an event consumer with an identity: a model, a prompt, the
// events that wake it and the tools it may call. See
// docs/architecture/agents.md section 3 and docs/agents.md.
//
// A revision of an Agent is immutable: model binding, prompt and tool
// grants change together or not at all. Revision() names it.
type Agent struct {
	TypeMeta `json:",inline"`
	Metadata ObjectMeta `json:"metadata"`
	Spec     AgentSpec  `json:"spec"`
}

// AgentSpec is what an agent is.
type AgentSpec struct {
	// Model names a Model resource the gateway serves.
	Model Ref `json:"model"`
	// Prompt is the system prompt. Either inline text or a file next to
	// the manifest; its content is part of the revision either way.
	Prompt Prompt `json:"prompt"`
	// Triggers are the events that start a session.
	Triggers []Trigger `json:"triggers"`
	// Tools are everything the agent may call. Everything else is denied.
	Tools []ToolGrant `json:"tools,omitempty"`
	// Delegation says whose authority the agent uses.
	Delegation Delegation `json:"delegation"`
	// Budget bounds one session.
	Budget Budget `json:"budget,omitempty"`
	// Input shapes the first message of a session.
	Input AgentInput `json:"input,omitempty"`
	// Reads declares the events the agent reads and the data fields it
	// relies on, checked against the event schemas.
	Reads []EventRead `json:"reads,omitempty"`
}

// Ref names another resource.
type Ref struct {
	Ref string `json:"ref"`
}

// Prompt is a system prompt.
type Prompt struct {
	Text string `json:"text,omitempty"`
	File string `json:"file,omitempty"`
}

// Trigger matches events by type and, optionally, subject. Subject is a
// path pattern where * matches one segment and ** any number.
type Trigger struct {
	Type    string `json:"type"`
	Subject string `json:"subject,omitempty"`
}

// ToolGrant grants one tool: a platform or custom tool by name, or one
// tool of a remote MCP server.
type ToolGrant struct {
	// Platform names a built-in tool, such as data.get, data.query or
	// data.search.
	Platform string `json:"platform,omitempty"`
	// MCP grants one tool of a remote MCP server.
	MCP *MCPTool `json:"mcp,omitempty"`
	// Collections limits data tools to these collections.
	Collections []string `json:"collections,omitempty"`
	// Fields limits data.update to these fields.
	Fields []string `json:"fields,omitempty"`
	// Risk "high" marks a tool that runs only under a recorded human
	// approval of that call (see docs/agents.md, "Approvals").
	Risk string `json:"risk,omitempty"`
	// Schema is a JSON Schema for what a data tool writes (data.create's
	// data, data.update's fields). The model is shown it, and a write that
	// does not match is refused before it reaches the Data API.
	Schema json.RawMessage `json:"schema,omitempty"`
	// Set fixes fields the model does not choose, applied after the
	// schema check. Values may use ${initiator} (who caused the trigger),
	// ${trigger.id}, ${trigger.subject}, ${object.bucket}, ${object.name}
	// and ${now}.
	Set map[string]string `json:"set,omitempty"`
}

// RiskHigh is the risk of a tool that needs a person's approval per call.
const RiskHigh = "high"

// MCPTool names one tool of an MCP server reached over streamable HTTP.
type MCPTool struct {
	// Server is the server's endpoint URL.
	Server string `json:"server"`
	// Tool is the tool's name on the server.
	Tool string `json:"tool"`
	// Name is what the model calls it (default mcp_{tool}). Letters,
	// digits, _ and - only.
	Name string `json:"name,omitempty"`
}

// ToolName is the name the model sees for this MCP tool.
func (m MCPTool) ToolName() string {
	if m.Name != "" {
		return m.Name
	}
	return "mcp_" + m.Tool
}

var modelToolName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

func (m MCPTool) validate() []string {
	var errs []string
	if u, err := url.Parse(m.Server); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		errs = append(errs, fmt.Sprintf("mcp.server %q must be an http(s) URL", m.Server))
	}
	if m.Tool == "" {
		errs = append(errs, "mcp.tool is required")
	}
	if !modelToolName.MatchString(m.ToolName()) {
		errs = append(errs, fmt.Sprintf("mcp tool name %q: letters, digits, _ and - only, at most 64", m.ToolName()))
	}
	return errs
}

// Delegation modes.
const (
	// OnBehalfOf: the agent acts for the person who caused the trigger,
	// with the intersection of its grant and that person's authority.
	OnBehalfOf = "onBehalfOf"
	// Self: the agent acts as itself, with its own grant.
	Self = "self"
)

// Delegation says whose authority the agent uses and how deep a chain of
// agents may go before this one refuses to act.
type Delegation struct {
	Mode    string   `json:"mode"`
	MaxHops int      `json:"maxHops,omitempty"`
	Scopes  []string `json:"scopes,omitempty"`
}

// Budget bounds a session. Zero means the platform default.
type Budget struct {
	TokensPerSession    int    `json:"tokensPerSession,omitempty"`
	ToolCallsPerSession int    `json:"toolCallsPerSession,omitempty"`
	Turns               int    `json:"turns,omitempty"`
	WallClock           string `json:"wallClock,omitempty"`
}

// AgentInput shapes the first message.
type AgentInput struct {
	// AttachObject attaches the image an object.v1.* trigger names.
	AttachObject bool `json:"attachObject,omitempty"`
}

// Model is a model binding served by the model gateway. Agents name a
// Model, never a provider, so swapping providers is a new Model revision.
type Model struct {
	TypeMeta `json:",inline"`
	Metadata ObjectMeta `json:"metadata"`
	Spec     ModelSpec  `json:"spec"`
}

// ModelSpec binds a name to a provider's model.
type ModelSpec struct {
	// Provider is "anthropic", "gemini", "hash" (deterministic embeddings
	// for tests and offline demos) or "fake" (tests).
	Provider string `json:"provider"`
	// Model is the provider's model id, e.g. claude-opus-5-5.
	Model string `json:"model"`
	// MaxTokens bounds one response.
	MaxTokens int `json:"maxTokens,omitempty"`
	// Effort is the provider's reasoning effort, where it has one.
	Effort string `json:"effort,omitempty"`
	// Dimensions is an embedding model's vector length (POST /v1/embed).
	// Empty: the provider's default.
	Dimensions int `json:"dimensions,omitempty"`
}

// ErrInvalid wraps manifest errors.
var ErrInvalid = errors.New("invalid manifest")

// LoadAgent reads an Agent manifest (YAML or JSON). A prompt file is read
// relative to the manifest and inlined.
func LoadAgent(file string) (*Agent, error) {
	var a Agent
	if err := load(file, "Agent", &a); err != nil {
		return nil, err
	}
	if a.Spec.Prompt.File != "" {
		b, err := os.ReadFile(path.Join(path.Dir(file), a.Spec.Prompt.File))
		if err != nil {
			return nil, err
		}
		a.Spec.Prompt.Text, a.Spec.Prompt.File = string(b), ""
	}
	return &a, a.Validate()
}

// LoadModel reads a Model manifest.
func LoadModel(file string) (*Model, error) {
	var m Model
	if err := load(file, "Model", &m); err != nil {
		return nil, err
	}
	if m.Metadata.Name == "" || m.Spec.Provider == "" || m.Spec.Model == "" {
		return nil, fmt.Errorf("%w: %s: model needs a name, provider and model", ErrInvalid, file)
	}
	if m.Spec.Dimensions < 0 || m.Spec.Dimensions > 16000 {
		return nil, fmt.Errorf("%w: %s: dimensions must be between 1 and 16000", ErrInvalid, file)
	}
	return &m, nil
}

func load(file, kind string, v any) error {
	b, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	if err := yaml.UnmarshalStrict(b, v); err != nil {
		return fmt.Errorf("%w: %s: %w", ErrInvalid, file, err)
	}
	var tm TypeMeta
	_ = yaml.Unmarshal(b, &tm)
	if tm.APIVersion != APIVersion || tm.Kind != kind {
		return fmt.Errorf("%w: %s: want %s %s, got %s %s", ErrInvalid, file, APIVersion, kind, tm.APIVersion, tm.Kind)
	}
	return nil
}

// Validate checks an agent.
func (a *Agent) Validate() error {
	var errs []string
	if a.Metadata.Name == "" {
		errs = append(errs, "metadata.name is required")
	}
	if a.Spec.Model.Ref == "" {
		errs = append(errs, "spec.model.ref is required")
	}
	if strings.TrimSpace(a.Spec.Prompt.Text) == "" {
		errs = append(errs, "spec.prompt is required")
	}
	if len(a.Spec.Triggers) == 0 {
		errs = append(errs, "spec.triggers needs at least one trigger")
	}
	switch a.Spec.Delegation.Mode {
	case OnBehalfOf, Self:
	default:
		errs = append(errs, fmt.Sprintf("spec.delegation.mode must be %q or %q", OnBehalfOf, Self))
	}
	for i, t := range a.Spec.Tools {
		switch {
		case t.Platform == "" && t.MCP == nil:
			errs = append(errs, fmt.Sprintf("spec.tools[%d]: platform or mcp is required", i))
		case t.Platform != "" && t.MCP != nil:
			errs = append(errs, fmt.Sprintf("spec.tools[%d]: platform and mcp are exclusive", i))
		case t.MCP != nil:
			for _, e := range t.MCP.validate() {
				errs = append(errs, fmt.Sprintf("spec.tools[%d]: %s", i, e))
			}
		}
		if t.Risk != "" && t.Risk != RiskHigh {
			errs = append(errs, fmt.Sprintf("spec.tools[%d]: risk must be empty or %q", i, RiskHigh))
		}
	}
	// A revision whose declared reads the schemas don't serve is refused,
	// so a rollout candidate with them never starts.
	if err := CheckReads(a.Spec.Reads); err != nil {
		errs = append(errs, "spec."+strings.ReplaceAll(err.Error(), "\n", "; spec."))
	}
	if len(errs) > 0 {
		return fmt.Errorf("%w: agent %s: %s", ErrInvalid, a.Metadata.Name, strings.Join(errs, "; "))
	}
	return nil
}

// Revision names this exact agent: a hash of its spec, prompt text
// included. Tokens and events carry it as agentrevision.
func (a *Agent) Revision() string {
	b, _ := json.Marshal(a.Spec)
	h := sha256.Sum256(b)
	return a.Metadata.Name + "-" + hex.EncodeToString(h[:])[:10]
}

// Matches reports whether an event of this type and subject triggers the
// agent.
func (a *Agent) Matches(typ, subject string) bool {
	for _, t := range a.Spec.Triggers {
		if t.Type == typ && (t.Subject == "" || MatchPath(t.Subject, subject)) {
			return true
		}
	}
	return false
}

// MatchPath matches a slash-separated path against a pattern where *
// matches one segment and a trailing ** matches one or more.
func MatchPath(pattern, p string) bool {
	ps, ss := strings.Split(strings.Trim(pattern, "/"), "/"), strings.Split(strings.Trim(p, "/"), "/")
	for i, seg := range ps {
		if seg == "**" {
			return i == len(ps)-1 && len(ss) > i
		}
		if i >= len(ss) || (seg != "*" && seg != ss[i]) {
			return false
		}
	}
	return len(ss) == len(ps)
}
