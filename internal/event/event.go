// Package event defines the Flyerbase event envelope: a CloudEvents 1.0 record
// with the extension attributes described in docs/events.md.
//
// Every state change in Flyerbase is one of these, appended to the commit log.
// The causality fields (correlationid, causationid, hops) and the agent fields
// are part of version 1 because adding them later would mean rewriting history.
package event

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/docs/schemas"
)

// SpecVersion is the only CloudEvents version Flyerbase emits.
const SpecVersion = "1.0"

// TypePrefix starts every Flyerbase event type.
const TypePrefix = "dev.flyerbase."

// MaxHops is the default limit on how long a chain of events causing events
// may get before the dispatcher refuses to deliver it.
const MaxHops = 16

// Event types emitted by the platform. Types are versioned so a consumer can
// filter on the payload shape it understands.
const (
	DocumentCreated = TypePrefix + "document.v1.created"
	DocumentUpdated = TypePrefix + "document.v1.updated"
	DocumentDeleted = TypePrefix + "document.v1.deleted"
	// DocumentErased: a document was removed for erasure (ADR-0014). It
	// carries no data, not even the last fields, and every consumer treats
	// it as a delete.
	DocumentErased = TypePrefix + "document.v1.erased"

	// The erasure ledger (ADR-0014): a request, its frozen plan, and the
	// record that it is done. completed carries no personal data.
	ErasureRequested = TypePrefix + "erasure.v1.requested"
	ErasurePlanned   = TypePrefix + "erasure.v1.planned"
	ErasureCompleted = TypePrefix + "erasure.v1.completed"

	ObjectFinalized = TypePrefix + "object.v1.finalized"
	ObjectDeleted   = TypePrefix + "object.v1.deleted"

	UserCreated = TypePrefix + "auth.v1.userCreated"
	UserDeleted = TypePrefix + "auth.v1.userDeleted"
	// UserLinked: an upstream identity was added to a user. When the user
	// was anonymous, this is the account upgrade.
	UserLinked = TypePrefix + "auth.v1.userLinked"
	// UserUpdated: roles or custom claims changed.
	UserUpdated = TypePrefix + "auth.v1.userUpdated"
	// AgentsUpdated: where a user's own agents are signed in changed, or one is still in
	// use. It holds all of them.
	AgentsUpdated = TypePrefix + "auth.v1.agentsUpdated"
	// UserSignedIn: a user signed in, and through which provider. A user's newest are kept.
	UserSignedIn = TypePrefix + "auth.v1.userSignedIn"
	// IdentityLinked is the uniqueness record for one upstream identity.
	IdentityLinked = TypePrefix + "auth.v1.identityLinked"

	RelationshipWritten = TypePrefix + "relationship.v1.written"
	RelationshipDeleted = TypePrefix + "relationship.v1.deleted"

	DecisionDiverged = TypePrefix + "decision.v1.diverged"

	AgentStep       = TypePrefix + "agent.v1.step"
	AgentShadowStep = TypePrefix + "agent.v1.shadowStep"
	ToolCalled      = TypePrefix + "tool.v1.called"
	ToolReturned    = TypePrefix + "tool.v1.returned"
	// AgentSessionEnded closes a session: done, failed or out of budget.
	AgentSessionEnded = TypePrefix + "agent.v1.sessionEnded"

	ModelUsage = TypePrefix + "model.v1.usage"
	// ModelEmbedded: the model gateway made embeddings (POST /v1/embed).
	ModelEmbedded     = TypePrefix + "model.v1.embedded"
	BudgetExhausted   = TypePrefix + "budget.v1.exhausted"
	SwarmLoopDetected = TypePrefix + "swarm.v1.loopDetected"
	// SwarmBudgetExhausted: a member of a swarm asked the model gateway for
	// more after the swarm used its shared token budget for the window.
	SwarmBudgetExhausted = TypePrefix + "swarm.v1.budgetExhausted"
	// SwarmTaskBudgetExhausted: a member asked the model gateway for more
	// for a board task after that task's attempt used its token cap.
	SwarmTaskBudgetExhausted = TypePrefix + "swarm.v1.taskBudgetExhausted"
	// SwarmRunRefused: the model gateway refused a call in a swarm run
	// because the run used its tokens or is over (ADR-0015).
	SwarmRunRefused = TypePrefix + "swarm.v1.runRefused"

	ApprovalRequested = TypePrefix + "approval.v1.requested"
	ApprovalGranted   = TypePrefix + "approval.v1.granted"
	ApprovalDenied    = TypePrefix + "approval.v1.denied"

	// ScheduleFired: a schedule's time came (internal/schedule).
	ScheduleFired = TypePrefix + "schedule.v1.fired"
	// TaskDispatched: a task enqueued on a queue (internal/tasks).
	TaskDispatched = TypePrefix + "task.v1.dispatched"
	// TopicPublished: a message published to a topic (internal/topics).
	TopicPublished = TypePrefix + "topic.v1.published"
	// JobFinished: a run of a job has ended (internal/jobs).
	JobFinished = TypePrefix + "job.v1.finished"
	// ConfigUpdated: a new revision of a flag set (internal/config).
	ConfigUpdated = TypePrefix + "config.v1.updated"
	// HostingReleased: a hosting channel now serves a release, for good or until
	// the end that the event gives it (internal/hosting).
	HostingReleased = TypePrefix + "hosting.v1.released"
	// HostingRemoved: a hosting channel was taken down (internal/hosting).
	HostingRemoved = TypePrefix + "hosting.v1.removed"

	// Messaging (internal/messaging): the device registry, sends, one receipt
	// per device, and whether a message is finished.
	TokenRegistered      = TypePrefix + "messaging.v1.tokenRegistered"
	TokenUnregistered    = TypePrefix + "messaging.v1.tokenUnregistered"
	TopicSubscribed      = TypePrefix + "messaging.v1.subscribed"
	TopicUnsubscribed    = TypePrefix + "messaging.v1.unsubscribed"
	MessageSendRequested = TypePrefix + "messaging.v1.sendRequested"
	MessageDelivered     = TypePrefix + "messaging.v1.delivered"
	MessageFailed        = TypePrefix + "messaging.v1.failed"
	MessageProgressed    = TypePrefix + "messaging.v1.progressed"
)

// AuthType says what kind of principal caused an event.
type AuthType string

// Principal kinds, matching the spec's authtype values.
const (
	AuthUser            AuthType = "user"
	AuthAnonymous       AuthType = "anonymous"
	AuthUnauthenticated AuthType = "unauthenticated"
	AuthWorkload        AuthType = "workload"
	AuthAgent           AuthType = "agent"
	AuthOperator        AuthType = "operator"
	AuthSystem          AuthType = "system"
)

// Sensitivity governs where an event may be delivered.
type Sensitivity string

// Sensitivity levels, from least to most restricted.
const (
	Public       Sensitivity = "public"
	Internal     Sensitivity = "internal"
	Confidential Sensitivity = "confidential"
	Restricted   Sensitivity = "restricted"
)

// Event is a CloudEvents 1.0 record in structured JSON mode.
//
// CloudEvents extension values must be strings, integers, booleans, URIs or
// timestamps, so list-like values such as Taint are comma separated.
type Event struct {
	// CloudEvents core attributes.
	SpecVersion     string    `json:"specversion"`
	ID              string    `json:"id"`
	Source          string    `json:"source"`
	Type            string    `json:"type"`
	Subject         string    `json:"subject,omitempty"`
	Time            time.Time `json:"time"`
	DataContentType string    `json:"datacontenttype,omitempty"`
	DataSchema      string    `json:"dataschema,omitempty"`

	// Position in the commit log. Empty until the append is acknowledged;
	// for document events it is also the document's version.
	Sequence     string `json:"sequence,omitempty"`
	PartitionKey string `json:"partitionkey,omitempty"`

	// W3C trace context, continued from the client into every consumer.
	TraceParent string `json:"traceparent,omitempty"`
	TraceState  string `json:"tracestate,omitempty"`

	// Who caused this, and which rules allowed it.
	AuthType        AuthType `json:"authtype"`
	AuthID          string   `json:"authid,omitempty"`
	RulesetRevision string   `json:"rulesetrevision,omitempty"`
	// FunctionRevision is the revision of the function that wrote the
	// event, from its verified workload token (never from the request), so
	// a bad revision's writes can be found and repaired.
	FunctionRevision string `json:"functionrevision,omitempty"`
	// Operator is who ran the command that made this change with an environment's own
	// keys, as that machine says: whoever holds the keys could have named somebody else.
	Operator string `json:"operator,omitempty"`
	// Imported marks a userCreated event of somebody who had their account at another
	// identity provider before, and kept its uid. They are new here and not to the app.
	Imported bool `json:"imported,omitempty"`

	// Causality. CorrelationID is shared by everything one request caused;
	// CausationID is the id of the event that directly caused this one.
	CorrelationID string `json:"correlationid"`
	CausationID   string `json:"causationid,omitempty"`
	Hops          int    `json:"hops"`

	Sensitivity Sensitivity `json:"sensitivity,omitempty"`

	// Set on every event of a batch or transaction, which the log commits
	// atomically and with consecutive sequences.
	TransactionID   string `json:"transactionid,omitempty"`
	TransactionSize int    `json:"transactionsize,omitempty"`

	// Agent fields, see docs/architecture/agents.md section 9.
	OnBehalfOf    string `json:"onbehalfof,omitempty"`
	AgentRevision string `json:"agentrevision,omitempty"`
	ApprovalID    string `json:"approvalid,omitempty"`
	Purpose       string `json:"purpose,omitempty"`
	Taint         string `json:"taint,omitempty"`

	Data json.RawMessage `json:"data,omitempty"`
}

// Validation errors. Validate wraps these, so callers can use errors.Is.
var (
	ErrInvalid = errors.New("invalid event")
	ErrTooDeep = errors.New("event chain too long")
)

// Validate checks the envelope rules in docs/events.md.
func (e *Event) Validate() error {
	var errs []string
	bad := func(f string, a ...any) { errs = append(errs, fmt.Sprintf(f, a...)) }

	if e.SpecVersion != SpecVersion {
		bad("specversion must be %q", SpecVersion)
	}
	if e.ID == "" {
		bad("id is required")
	}
	if e.Source == "" {
		bad("source is required")
	} else if _, err := url.Parse(e.Source); err != nil {
		bad("source must be a URI reference: %v", err)
	}
	if !strings.HasPrefix(e.Type, TypePrefix) {
		bad("type must start with %q", TypePrefix)
	}
	if e.Time.IsZero() {
		bad("time is required")
	}
	switch e.AuthType {
	case AuthUser, AuthAnonymous, AuthWorkload, AuthAgent, AuthOperator:
		if e.AuthID == "" {
			bad("authid is required for authtype %q", e.AuthType)
		}
	case AuthUnauthenticated, AuthSystem:
	case "":
		bad("authtype is required")
	default:
		bad("unknown authtype %q", e.AuthType)
	}
	if e.AuthType == AuthAgent {
		if e.AgentRevision == "" {
			bad("agentrevision is required for agent events")
		}
	} else if e.OnBehalfOf != "" || e.AgentRevision != "" {
		bad("onbehalfof and agentrevision are only valid for authtype agent")
	}
	if e.FunctionRevision != "" && e.AuthType != AuthWorkload {
		bad("functionrevision is only valid for authtype workload")
	}
	if e.Operator != "" && e.AuthType != AuthOperator && e.AuthType != AuthSystem {
		bad("operator is only valid for authtype operator or system")
	}
	if e.CorrelationID == "" {
		bad("correlationid is required")
	}
	if e.Hops < 0 {
		bad("hops must not be negative")
	}
	if e.Hops > 0 && e.CausationID == "" {
		bad("causationid is required when hops > 0")
	}
	switch e.Sensitivity {
	case "", Public, Internal, Confidential, Restricted:
	default:
		bad("unknown sensitivity %q", e.Sensitivity)
	}
	if e.TraceParent != "" && !validTraceParent(e.TraceParent) {
		bad("traceparent is not W3C trace context")
	}
	if len(e.Data) > 0 && !json.Valid(e.Data) {
		bad("data must be JSON")
	}
	if len(errs) > 0 {
		return fmt.Errorf("%w: %s", ErrInvalid, strings.Join(errs, "; "))
	}
	if e.Hops > MaxHops {
		return fmt.Errorf("%w: %d hops, limit %d", ErrTooDeep, e.Hops, MaxHops)
	}
	return nil
}

// validTraceParent checks the version-00 shape: 00-<32 hex>-<16 hex>-<2 hex>.
func validTraceParent(s string) bool {
	p := strings.Split(s, "-")
	if len(p) != 4 || len(p[0]) != 2 || len(p[1]) != 32 || len(p[2]) != 16 || len(p[3]) != 2 {
		return false
	}
	for _, part := range p {
		for _, c := range part {
			if !strings.ContainsRune("0123456789abcdef", c) {
				return false
			}
		}
	}
	return p[1] != strings.Repeat("0", 32) && p[2] != strings.Repeat("0", 16)
}

// Origin describes who and what starts a new chain of events.
type Origin struct {
	Source        string
	AuthType      AuthType
	AuthID        string
	TraceParent   string
	Sensitivity   Sensitivity
	OnBehalfOf    string
	AgentRevision string
	// FunctionRevision of a workload principal, from its token.
	FunctionRevision string
	// Operator ran the command, for a change made with an environment's own keys.
	Operator string
}

// New starts a new causal chain: the event is its own correlation root.
func New(typ, subject string, o Origin, data any) (*Event, error) {
	raw, err := marshalData(data)
	if err != nil {
		return nil, err
	}
	id := NewID()
	return &Event{
		SpecVersion: SpecVersion, ID: id, Source: o.Source, Type: typ, Subject: subject,
		Time: time.Now().UTC(), DataContentType: "application/json", DataSchema: schemas.DataSchema(typ),
		TraceParent: o.TraceParent, AuthType: o.AuthType, AuthID: o.AuthID,
		CorrelationID: id, Hops: 0, Sensitivity: o.Sensitivity,
		OnBehalfOf: o.OnBehalfOf, AgentRevision: o.AgentRevision, FunctionRevision: o.FunctionRevision,
		Operator: o.Operator,
		Data:     raw,
	}, nil
}

// CausedBy makes an event caused by parent: same correlation, parent as the
// cause, one more hop, same trace, and at least the parent's sensitivity and
// taint. The actor (o) may differ from the parent's, e.g. a function reacting
// to a user's write.
func CausedBy(parent *Event, typ, subject string, o Origin, data any) (*Event, error) {
	e, err := New(typ, subject, o, data)
	if err != nil {
		return nil, err
	}
	e.CorrelationID = parent.CorrelationID
	e.CausationID = parent.ID
	e.Hops = parent.Hops + 1
	if e.TraceParent == "" {
		e.TraceParent = parent.TraceParent
	}
	if rank(parent.Sensitivity) > rank(e.Sensitivity) {
		e.Sensitivity = parent.Sensitivity
	}
	e.Taint = mergeTaint(parent.Taint, e.Taint)
	if e.Hops > MaxHops {
		return nil, fmt.Errorf("%w: %d hops, limit %d", ErrTooDeep, e.Hops, MaxHops)
	}
	return e, nil
}

func rank(s Sensitivity) int {
	switch s {
	case Public:
		return 1
	case Internal:
		return 2
	case Confidential:
		return 3
	case Restricted:
		return 4
	}
	return 0
}

func mergeTaint(a, b string) string {
	seen := map[string]bool{}
	var out []string
	for _, t := range strings.Split(a+","+b, ",") {
		t = strings.TrimSpace(t)
		if t != "" && !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	return strings.Join(out, ",")
}

func marshalData(data any) (json.RawMessage, error) {
	switch d := data.(type) {
	case nil:
		return nil, nil
	case json.RawMessage:
		return d, nil
	case []byte:
		return json.RawMessage(d), nil
	default:
		return json.Marshal(d)
	}
}

// DocumentData is the payload of document.v1.* events.
type DocumentData struct {
	Old        map[string]any `json:"old,omitempty"`
	New        map[string]any `json:"new,omitempty"`
	UpdateMask []string       `json:"updateMask,omitempty"`
	// Types names the Firestore types of values in New that are not plain
	// JSON, by field path (ADR-0016): timestamp, bytes, reference,
	// geopoint or double.
	Types map[string]string `json:"types,omitempty"`
}

// Document is the data of a document.v1.* event. New is nil only when the
// event removes the document: an empty document's event leaves it out, and
// reads as one with no fields.
func (e Event) Document() (DocumentData, error) {
	var d DocumentData
	if len(e.Data) > 0 {
		if err := Unmarshal(e.Data, &d); err != nil {
			return DocumentData{}, err
		}
	}
	switch {
	case Removes(e.Type):
		d.New, d.Types = nil, nil
	case d.New == nil:
		d.New = map[string]any{}
	}
	return d, nil
}

// ObjectData is the payload of object.v1.* events.
type ObjectData struct {
	Bucket      string `json:"bucket"`
	Name        string `json:"name"`
	Size        int64  `json:"size"`
	ContentType string `json:"contentType"`
	MD5Hash     string `json:"md5Hash,omitempty"`
	Generation  string `json:"generation,omitempty"`
	// TimeCreated is the original creation time of an imported object.
	TimeCreated string `json:"timeCreated,omitempty"`
}

// Removes reports whether an event of type t removes its document: a delete
// or an erasure.
func Removes(t string) bool { return t == DocumentDeleted || t == DocumentErased }
