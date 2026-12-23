// Package flyertriage holds the flyer triage demo (epic #40). This test
// proves its rules: an agent acting for a user never gets more than both
// its own grant and that user allow, and flagged events need a person.
package flyertriage

import (
	"context"
	"testing"

	"github.com/cedar-policy/cedar-go/types"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/rules"
)

func engine(t *testing.T) *rules.Engine {
	t.Helper()
	rs, err := rules.LoadDir("rules")
	if err != nil {
		t.Fatal(err)
	}
	e := rules.New(rs)
	coll := []types.EntityUID{types.NewEntityUID("Collection", "events")}
	e.Loader = rules.MapLoader{
		types.NewEntityUID("Event", "e1"):      {Attrs: map[string]any{"owner": "alice", "status": "flagged"}, Parents: coll},
		types.NewEntityUID("Event", "e2"):      {Attrs: map[string]any{"owner": "alice", "status": "flagged"}, Parents: coll},
		types.NewEntityUID("Approval", "ok1"):  {Attrs: map[string]any{"event": "e1", "decision": "granted", "approver": "carol"}},
		types.NewEntityUID("Approval", "no1"):  {Attrs: map[string]any{"event": "e1", "decision": "denied", "approver": "carol"}},
		types.NewEntityUID("Approval", "oth1"): {Attrs: map[string]any{"event": "e2", "decision": "granted", "approver": "carol"}},
	}
	return e
}

var (
	alice     = caller.Principal{AuthType: event.AuthUser, ID: "alice"}
	carol     = caller.Principal{AuthType: event.AuthUser, ID: "carol", Roles: []string{"approver"}}
	publisher = caller.Principal{AuthType: event.AuthWorkload, ID: "publisher", Roles: []string{"publisher"}}
)

// extractor acts for alice with the given delegated scopes.
func extractor(scopes ...string) caller.Principal {
	return caller.Principal{
		AuthType: event.AuthAgent, ID: "flyer-extractor", AgentRev: "flyer-extractor-1",
		OnBehalfOf: "alice", Scopes: scopes, Hops: 1,
	}
}

// checker acts as itself.
func checker(hops int) caller.Principal {
	return caller.Principal{
		AuthType: event.AuthAgent, ID: "flyer-checker", AgentRev: "flyer-checker-1",
		Scopes: []string{"events:read", "events:check"}, Hops: hops,
	}
}

// guide is a member of the weekend-guide swarm, acting as itself.
func guide(scopes ...string) caller.Principal {
	return caller.Principal{AuthType: event.AuthAgent, ID: "guide-writer", AgentRev: "guide-writer-1", Scopes: scopes}
}

func boardDoc(id string) rules.Ref {
	return rules.Ref{Type: "Board", ID: id, Properties: map[string]any{"topic": "Write a blurb", "role": "write", "status": "open"},
		Parents: []rules.Ref{{Type: "Collection", ID: "boards"}}}
}

func eventDoc(id, owner, status string) rules.Ref {
	return rules.Ref{Type: "Event", ID: id, Properties: map[string]any{"owner": owner, "status": status},
		Parents: []rules.Ref{{Type: "Collection", ID: "events"}}}
}

func object(path, owner string) rules.Ref {
	return rules.Ref{Type: "StorageObject", ID: path,
		Properties: map[string]any{"path": path, "owner": owner, "size": 1000, "contentType": "image/png"},
		Parents:    []rules.Ref{{Type: "Folder", ID: "flyers"}}}
}

func mask(fields ...string) map[string]any {
	m := make([]any, len(fields))
	for i, f := range fields {
		m[i] = f
	}
	return map[string]any{"updateMask": m}
}

func TestAuthorityOnlyNarrows(t *testing.T) {
	e := engine(t)
	cases := []struct {
		name string
		p    caller.Principal
		r    rules.Request
		want bool
	}{
		// The extractor, acting for alice.
		{"extractor writes alice's event", extractor("events:write", "flyers:read"),
			rules.Request{Action: "create", Resource: eventDoc("n1", "alice", "pending")}, true},
		{"extractor cannot write bob's event: alice could not", extractor("events:write", "flyers:read"),
			rules.Request{Action: "create", Resource: eventDoc("n1", "bob", "pending")}, false},
		{"extractor cannot pre-approve: alice could not", extractor("events:write", "flyers:read"),
			rules.Request{Action: "create", Resource: eventDoc("n1", "alice", "ok")}, false},
		{"extractor without the scope cannot write, though alice could", extractor("flyers:read"),
			rules.Request{Action: "create", Resource: eventDoc("n1", "alice", "pending")}, false},
		{"extractor reads alice's flyer", extractor("events:write", "flyers:read"),
			rules.Request{Action: "readObject", Resource: object("flyers/alice/a.png", "alice")}, true},
		{"extractor cannot read bob's flyer: alice could not", extractor("events:write", "flyers:read"),
			rules.Request{Action: "readObject", Resource: object("flyers/bob/b.png", "bob")}, false},
		{"alice herself can read her flyer", alice,
			rules.Request{Action: "readObject", Resource: object("flyers/alice/a.png", "alice")}, true},
		{"extractor cannot read events: no grant, though alice could", extractor("events:write", "flyers:read"),
			rules.Request{Action: "get", Resource: eventDoc("e1", "alice", "pending")}, false},

		// The checker, acting as itself.
		{"checker sets status and flags", checker(2),
			rules.Request{Action: "update", Resource: eventDoc("e1", "alice", "pending"), Context: mask("status", "flags")}, true},
		{"checker cannot edit the title", checker(2),
			rules.Request{Action: "update", Resource: eventDoc("e1", "alice", "pending"), Context: mask("status", "title")}, false},
		{"checker cannot publish", checker(2),
			rules.Request{Action: "update", Resource: eventDoc("e1", "alice", "ok"), Context: mask("published")}, false},
		{"checker past the hop limit is refused", checker(4),
			rules.Request{Action: "update", Resource: eventDoc("e1", "alice", "pending"), Context: mask("status")}, false},
		{"checker cannot delete", checker(2),
			rules.Request{Action: "delete", Resource: eventDoc("e1", "alice", "pending")}, false},

		// The weekend-guide swarm's members, acting as themselves on the board.
		{"guide member writes the board", guide("boards:write"),
			rules.Request{Action: "update", Resource: boardDoc("blurb-1")}, true},
		{"guide member posts a task", guide("boards:write"),
			rules.Request{Action: "create", Resource: boardDoc("intro")}, true},
		{"guide member cannot delete a task", guide("boards:write"),
			rules.Request{Action: "delete", Resource: boardDoc("intro")}, false},
		{"agent without the board scope cannot read it", checker(1),
			rules.Request{Action: "get", Resource: boardDoc("blurb-1")}, false},
		{"guide member cannot touch events", guide("boards:write"),
			rules.Request{Action: "get", Resource: eventDoc("e1", "alice", "pending")}, false},
		{"people cannot read the board through the Data API", alice,
			rules.Request{Action: "get", Resource: boardDoc("blurb-1")}, false},

		// People.
		{"alice cannot set her own status", alice,
			rules.Request{Action: "update", Resource: eventDoc("e1", "alice", "flagged"), Context: mask("status")}, false},
		{"alice fixes her title", alice,
			rules.Request{Action: "update", Resource: eventDoc("e1", "alice", "flagged"), Context: mask("title")}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d, err := caller.Decide(context.Background(), e, c.p, c.r)
			if err != nil {
				t.Fatal(err)
			}
			if d.Allow != c.want {
				t.Fatalf("allow = %v, want %v (reasons %v, errors %v)", d.Allow, c.want, d.Reasons, d.Errors)
			}
		})
	}
}

func TestFlaggedEventsNeedApproval(t *testing.T) {
	e := engine(t)
	publish := func(status, approval string) rules.Request {
		c := mask("published", "publishedAt")
		if approval != "" {
			c["approval"] = approval
		}
		return rules.Request{Action: "update", Resource: eventDoc("e1", "alice", status), Context: c}
	}
	cases := []struct {
		name string
		p    caller.Principal
		r    rules.Request
		want bool
	}{
		{"publisher publishes a checked event", publisher, publish("ok", ""), true},
		{"nothing publishes an unchecked event", publisher, publish("pending", ""), false},
		{"publisher cannot publish a flagged event", publisher, publish("flagged", ""), false},
		{"a made-up approval does not count", publisher, publish("flagged", "forged"), false},
		{"a denied approval does not count", publisher, publish("flagged", "no1"), false},
		{"another event's approval does not count", publisher, publish("flagged", "oth1"), false},
		{"publisher publishes once approved", publisher, publish("flagged", "ok1"), true},
		{"an agent cannot publish even with an approval", checker(1), publish("flagged", "ok1"), false},
		{"alice cannot publish her own event", alice, publish("ok", ""), false},

		{"approver records an approval", carol, rules.Request{Action: "create", Resource: rules.Ref{Type: "Approval", ID: "a9",
			Properties: map[string]any{"event": "e1", "decision": "granted", "approver": "carol"}}}, true},
		{"approver cannot sign as someone else", carol, rules.Request{Action: "create", Resource: rules.Ref{Type: "Approval", ID: "a9",
			Properties: map[string]any{"event": "e1", "decision": "granted", "approver": "dave"}}}, false},
		{"owner cannot approve her own event", caller.Principal{AuthType: event.AuthUser, ID: "alice", Roles: []string{"approver"}},
			rules.Request{Action: "create", Resource: rules.Ref{Type: "Approval", ID: "a9",
				Properties: map[string]any{"event": "e1", "decision": "granted", "approver": "alice"}}}, false},
		{"an agent acting for an approver cannot approve",
			caller.Principal{AuthType: event.AuthAgent, ID: "helper", AgentRev: "helper-1", OnBehalfOf: "carol",
				OnBehalfRoles: []string{"approver"}, Scopes: []string{"events:write"}, Hops: 1},
			rules.Request{Action: "create", Resource: rules.Ref{Type: "Approval", ID: "a9",
				Properties: map[string]any{"event": "e1", "decision": "granted", "approver": "carol"}}}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d, err := caller.Decide(context.Background(), e, c.p, c.r)
			if err != nil {
				t.Fatal(err)
			}
			if d.Allow != c.want {
				t.Fatalf("allow = %v, want %v (reasons %v, errors %v)", d.Allow, c.want, d.Reasons, d.Errors)
			}
		})
	}
}
