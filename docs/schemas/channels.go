package schemas

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// A Channel is a family of NATS subjects that events are published on.
// Address is a subject template: each {param} is one token, except Rest,
// which is the last parameter and spans one or more tokens. Channels is
// the source of asyncapi/events.asyncapi.json (go test ./docs/schemas
// -run TestAsyncAPI -update), and eventtest.CheckStream checks that every
// event a test publishes is on a channel that lists its type.
type Channel struct {
	Name        string
	Address     string
	Rest        string
	Stream      string
	Description string
	Params      map[string]string
	Types       []string // without the dev.flyerbase. prefix
}

var env = map[string]string{
	"project": "Project name: lowercase letters, digits and dashes.",
	"env":     "Environment name: lowercase letters, digits and dashes.",
}

func params(kv ...string) map[string]string {
	m := map[string]string{"project": env["project"], "env": env["env"]}
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i]] = kv[i+1]
	}
	return m
}

const escaped = " Escaped: letters, digits, - and _ pass through, any other byte becomes ~XX."

// Channels lists every subject family that carries Flyerbase's own events.
var Channels = []Channel{
	{Name: "documents", Address: "fb.{project}.{env}.db.{database}.doc.{path}", Rest: "path",
		Stream: "FB_{PROJECT}_{ENV}_DB_{DATABASE}", Description: "A database's commit log: one event per document write, in commit order.",
		Params: params("database", "Database name.", "path", "Document path, one token per segment (collection, id, ...)."+escaped),
		Types:  []string{"document.v1.created", "document.v1.updated", "document.v1.deleted", "document.v1.erased", "approval.v1.granted", "approval.v1.denied"}},
	{Name: "objects", Address: "fb.{project}.{env}.bucket.{bucket}.obj.{name}", Rest: "name",
		Stream: "FB_{PROJECT}_{ENV}_STORAGE", Description: "Storage object changes.",
		Params: params("bucket", "Bucket name.", "name", "Object name, one token per segment."+escaped),
		Types:  []string{"object.v1.finalized", "object.v1.deleted"}},
	{Name: "authUsers", Address: "fb.{project}.{env}.auth.user.{uid}",
		Stream: "FB_{PROJECT}_{ENV}_AUTH", Description: "Identity events about one user.",
		Params: params("uid", "User id."+escaped),
		Types:  []string{"auth.v1.userCreated", "auth.v1.userLinked", "auth.v1.userUpdated", "auth.v1.userDeleted"}},
	{Name: "erasure", Address: "fb.{project}.{env}.erasure.{request}",
		Stream: "FB_{PROJECT}_{ENV}_ERASURE", Description: "The erasure ledger (ADR-0014): one subject per request, never compacted or aged out.",
		Params: params("request", "Erasure request id."),
		Types:  []string{"erasure.v1.requested", "erasure.v1.planned", "erasure.v1.completed"}},
	{Name: "authLinks", Address: "fb.{project}.{env}.auth.link.{issuer}.{sub}",
		Stream: "FB_{PROJECT}_{ENV}_AUTH", Description: "Which user an upstream identity belongs to; the last message per subject is the link.",
		Params: params("issuer", "Upstream issuer URL."+escaped, "sub", "Upstream subject."+escaped),
		Types:  []string{"auth.v1.identityLinked"}},
	{Name: "authAgents", Address: "fb.{project}.{env}.auth.agents.{uid}",
		Stream: "FB_{PROJECT}_{ENV}_AUTH", Description: "Where a user's own agents are signed in; only the last message per subject is kept.",
		Params: params("uid", "User id."+escaped),
		Types:  []string{"auth.v1.agentsUpdated"}},
	{Name: "authSignIns", Address: "fb.{project}.{env}.auth.signins.{uid}",
		Stream: "FB_{PROJECT}_{ENV}_AUTH", Description: "A user's sign-ins and the provider of each; the newest 20 per subject are kept.",
		Params: params("uid", "User id."+escaped),
		Types:  []string{"auth.v1.userSignedIn"}},
	{Name: "relationships", Address: "fb.{project}.{env}.rel.{objectType}.{objectId}",
		Stream: "FB_{PROJECT}_{ENV}_REL", Description: "Relationship tuple writes and deletes, by object.",
		Params: params("objectType", "Object type."+escaped, "objectId", "Object id."+escaped),
		Types:  []string{"relationship.v1.written", "relationship.v1.deleted"}},
	{Name: "decisions", Address: "fb.system.{env}.decisions",
		Description: "The rules service's decision log, and divergences of a shadow ruleset.",
		Params:      map[string]string{"env": env["env"]},
		Types:       []string{"decision.v1.made", "decision.v1.diverged"}},
	{Name: "deploys", Address: "fb.{project}.{env}.deploy.{rollout}",
		Stream: "FB_{PROJECT}_{ENV}_DEPLOY", Description: "Rollout progress and revision changes of one rollout.",
		Params: params("rollout", "Rollout id."+escaped),
		Types:  []string{"rollout.v1.progressed", "revision.v1.promoted", "revision.v1.rolledBack"}},
	{Name: "agentSessions", Address: "fb.{project}.{env}.agent.{agent}.session.{session}",
		Stream: "FB_{PROJECT}_{ENV}_AGENTS", Description: "One agent session: steps, tool calls and how it ended.",
		Params: params("agent", "Agent name."+escaped, "session", "Session id."+escaped),
		Types:  []string{"agent.v1.step", "agent.v1.shadowStep", "agent.v1.sessionEnded", "tool.v1.called", "tool.v1.returned", "approval.v1.requested", "swarm.v1.loopDetected"}},
	{Name: "agentUsage", Address: "fb.{project}.{env}.agent.{agent}.usage",
		Stream: "FB_{PROJECT}_{ENV}_AGENTS", Description: "Model usage and budgets of one agent, and embeddings made for an agent or a workload.",
		Params: params("agent", "Agent or workload name."+escaped),
		Types:  []string{"model.v1.usage", "model.v1.embedded", "budget.v1.exhausted", "swarm.v1.budgetExhausted", "swarm.v1.taskBudgetExhausted", "swarm.v1.runRefused"}},
	{Name: "config", Address: "fb.{project}.{env}.config.{set}",
		Stream: "FB_{PROJECT}_{ENV}_CONFIG", Description: "Config API releases; the last message per subject is the live config.",
		Params: params("set", "Config set, such as web or mobile."),
		Types:  []string{"config.v1.updated"}},
	{Name: "hosting", Address: "fb.{project}.{env}.hosting.{site}.{channel}",
		Stream: "FB_{PROJECT}_{ENV}_HOSTING", Description: "Hosting releases and removals; the last message per subject is what a channel serves, or that it was taken down.",
		Params: params("site", "Site name.", "channel", "Channel, such as live or a preview."),
		Types:  []string{"hosting.v1.released", "hosting.v1.removed"}},
	{Name: "messagingTokens", Address: "fb.{project}.{env}.messaging.token.{token}",
		Stream: "FB_{PROJECT}_{ENV}_MESSAGING", Description: "Device token registry, by token.",
		Params: params("token", "Token id: a hash of provider and token."),
		Types:  []string{"messaging.v1.tokenRegistered", "messaging.v1.tokenUnregistered"}},
	{Name: "messagingUsers", Address: "fb.{project}.{env}.messaging.user.{uid}.{token}",
		Stream: "FB_{PROJECT}_{ENV}_MESSAGING", Description: "Device token registry, by user.",
		Params: params("uid", "User id."+escaped, "token", "Token id."),
		Types:  []string{"messaging.v1.tokenRegistered", "messaging.v1.tokenUnregistered"}},
	{Name: "messagingTopics", Address: "fb.{project}.{env}.messaging.topic.{topic}.{token}",
		Stream: "FB_{PROJECT}_{ENV}_MESSAGING", Description: "Topic subscriptions, by topic and token.",
		Params: params("topic", "Topic name.", "token", "Token id."),
		Types:  []string{"messaging.v1.subscribed", "messaging.v1.unsubscribed"}},
	{Name: "messageSends", Address: "fb.{project}.{env}.messages.send",
		Stream: "FB_{PROJECT}_{ENV}_MESSAGES", Description: "Requests to send a message; the sender consumes them.",
		Params: params(),
		Types:  []string{"messaging.v1.sendRequested"}},
	{Name: "messageReceipts", Address: "fb.{project}.{env}.messages.receipt.{message}",
		Stream: "FB_{PROJECT}_{ENV}_MESSAGES", Description: "What happened to each sent message.",
		Params: params("message", "Message id: the sendRequested event's id."),
		Types:  []string{"messaging.v1.delivered", "messaging.v1.failed"}},
	{Name: "messageProgress", Address: "fb.{project}.{env}.messages.progress.{message}",
		Stream: "FB_{PROJECT}_{ENV}_MESSAGES", Description: "Whether each sent message is finished; the last message per subject counts.",
		Params: params("message", "Message id: the sendRequested event's id."),
		Types:  []string{"messaging.v1.progressed"}},
	{Name: "schedules", Address: "fb.{project}.{env}.schedule.fired.{schedule}",
		Stream: "FB_{PROJECT}_{ENV}_SCHEDULES", Description: "One event each time a schedule comes due.",
		Params: params("schedule", "Schedule name."),
		Types:  []string{"schedule.v1.fired"}},
	{Name: "topics", Address: "fb.{project}.{env}.topic.{topic}",
		Stream: "FB_{PROJECT}_{ENV}_TOPICS", Description: "Messages published to a topic; each subscribed Function gets every one.",
		Params: params("topic", "Topic name."+escaped),
		Types:  []string{"topic.v1.published"}},
	{Name: "jobs", Address: "fb.{project}.{env}.job.{job}",
		Stream: "FB_{PROJECT}_{ENV}_JOBS", Description: "One event when a run of a job has ended.",
		Params: params("job", "Job name."),
		Types:  []string{"job.v1.finished"}},
	{Name: "taskQueues", Address: "fb.{project}.{env}.task.q.{queue}",
		Stream: "FB_{PROJECT}_{ENV}_TASKS", Description: "Tasks ready to run, by queue.",
		Params: params("queue", "Queue name."),
		Types:  []string{"task.v1.dispatched"}},
	{Name: "taskDelays", Address: "fb.{project}.{env}.task.delay.{queue}.{task}",
		Stream: "FB_{PROJECT}_{ENV}_TASKS", Description: "Tasks waiting for their time, one subject each.",
		Params: params("queue", "Queue name.", "task", "Task event id."+escaped),
		Types:  []string{"task.v1.dispatched"}},
}

// CheckSubject reports whether an event of type typ may be published on
// subj: some channel that lists typ must match it. Types without a schema
// are not checked.
func CheckSubject(typ, subj string) error { return mustLoad().CheckSubject(typ, subj) }

// CheckSubject checks typ and subj against the set's types and Channels.
func (s *Set) CheckSubject(typ, subj string) error {
	if _, ok := s.uris[typ]; !ok {
		return nil
	}
	short := strings.TrimPrefix(typ, TypePrefix)
	var addrs []string
	for _, c := range Channels {
		for _, t := range c.Types {
			if t != short {
				continue
			}
			if c.matches(subj) {
				return nil
			}
			addrs = append(addrs, c.Address)
		}
	}
	if len(addrs) == 0 {
		return fmt.Errorf("%w: %s is on no channel", ErrInvalid, typ)
	}
	return fmt.Errorf("%w: %s on subject %s, want %s", ErrInvalid, typ, subj, strings.Join(addrs, " or "))
}

func (c Channel) matches(subj string) bool {
	want := strings.Split(c.Address, ".")
	got := strings.Split(subj, ".")
	for i, w := range want {
		if i >= len(got) || got[i] == "" {
			return false
		}
		if strings.HasPrefix(w, "{") {
			if w == "{"+c.Rest+"}" {
				return i == len(want)-1
			}
			continue
		}
		if w != got[i] {
			return false
		}
	}
	return len(got) == len(want)
}

// TypePrefix starts every Flyerbase event type.
const TypePrefix = "dev.flyerbase."

// AsyncAPI renders Channels and the embedded schemas as an AsyncAPI 3.1
// document: one message per event type, whose payload is the structured
// CloudEvent (the envelope with type, dataschema and data pinned).
func AsyncAPI() ([]byte, error) {
	s, err := load()
	if err != nil {
		return nil, err
	}
	types := s.Types()
	onChannel := map[string]bool{}
	channels := map[string]any{}
	operations := map[string]any{}
	for _, c := range Channels {
		msgs := map[string]any{}
		var refs []any
		for _, t := range c.Types {
			if _, ok := s.uris[TypePrefix+t]; !ok {
				return nil, fmt.Errorf("channel %s: %s has no schema", c.Name, t)
			}
			onChannel[t] = true
			msgs[t] = map[string]any{"$ref": "#/components/messages/" + t}
			refs = append(refs, map[string]any{"$ref": "#/channels/" + c.Name + "/messages/" + t})
		}
		ps := map[string]any{}
		for name, desc := range c.Params {
			if !strings.Contains(c.Address, "{"+name+"}") {
				return nil, fmt.Errorf("channel %s: parameter %s is not in the address", c.Name, name)
			}
			p := map[string]any{"description": desc}
			if name == c.Rest {
				p["x-flyerbase-tokens"] = "one or more"
			}
			ps[name] = p
		}
		ch := map[string]any{"address": c.Address, "description": c.Description, "parameters": ps, "messages": msgs}
		if c.Stream != "" {
			ch["x-flyerbase-stream"] = c.Stream
		}
		channels[c.Name] = ch
		operations["receive"+strings.ToUpper(c.Name[:1])+c.Name[1:]] = map[string]any{
			"action": "receive", "channel": map[string]any{"$ref": "#/channels/" + c.Name}, "messages": refs,
		}
	}
	messages := map[string]any{}
	payloads := map[string]any{}
	idx, err := readIndex(files)
	if err != nil {
		return nil, err
	}
	for _, typ := range types {
		short := strings.TrimPrefix(typ, TypePrefix)
		if !onChannel[short] {
			return nil, fmt.Errorf("%s is on no channel", typ)
		}
		messages[short] = map[string]any{
			"name": typ, "title": short, "contentType": "application/cloudevents+json",
			"payload": map[string]any{"$ref": "#/components/schemas/" + short},
		}
		payloads[short] = map[string]any{"allOf": []any{
			map[string]any{"$ref": "../event-v1.schema.json"},
			map[string]any{"type": "object", "required": []any{"type", "data"}, "properties": map[string]any{
				"type":       map[string]any{"const": typ},
				"dataschema": map[string]any{"const": s.uris[typ]},
				"data":       map[string]any{"$ref": "../" + idx[typ]},
			}},
		}}
	}
	doc := map[string]any{
		"asyncapi": "3.1.0",
		"info": map[string]any{"title": "Flyerbase events", "version": "v1",
			"description": "Every event Flyerbase itself publishes, by NATS subject. Generated from docs/schemas/channels.go and events/index.json; do not edit by hand. docs/events.md explains subjects, streams and versioning."},
		"defaultContentType": "application/cloudevents+json",
		"servers": map[string]any{"nats": map[string]any{"host": "nats:4222", "protocol": "nats",
			"description": "The NATS JetStream backbone. Each project environment is the NATS account fb-{project}-{env}."}},
		"channels":   channels,
		"operations": operations,
		"components": map[string]any{"messages": messages, "schemas": payloads},
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	if err := enc.Encode(doc); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
