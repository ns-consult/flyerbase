package flyertriage

import (
	"context"
	"fmt"
	"testing"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/event"
)

// Flagged events wait for a person (#37): nobody publishes one until an
// approver records a granted approval for it, and the publish names it.
func TestFlaggedEventNeedsApproval(t *testing.T) {
	s := dataStack(t)
	ctx := context.Background()
	ext := caller.Claims{Sub: "flyer-extractor", Kind: "agent", AgentRev: "x", ActOnBehalf: "alice", Scope: "events:write", Hops: 1}
	chk := caller.Claims{Sub: "flyer-checker", Kind: "agent", AgentRev: "y", Scope: "events:read events:check"}
	pub := caller.Claims{Sub: "publisher", Kind: "workload", Roles: []string{"publisher"}}
	carol := caller.Claims{Sub: "carol", Roles: []string{"approver"}}
	alice := caller.Claims{Sub: "alice", Roles: []string{"approver"}}

	must := func(want int, c caller.Claims, method, path string, body any, cause *dataapi.Cause) map[string]any {
		t.Helper()
		st, out := s.do(t, c, method, path, body, cause)
		if st != want {
			t.Fatalf("%s %s as %s: %d, want %d: %v", method, path, c.Sub, st, want, out)
		}
		return out
	}
	publish := map[string]any{"published": true, "publishedAt": "2027-03-01T10:00:00Z"}
	const pubPath = "events/e1?updateMask=published,publishedAt"

	must(201, ext, "POST", "events/e1", map[string]any{"owner": "alice", "status": "pending", "title": "Poetry Slam"}, nil)
	// Not checked yet: nobody publishes.
	must(403, pub, "PATCH", pubPath, publish, nil)
	flagged := must(200, chk, "PATCH", "events/e1?updateMask=status,flags", map[string]any{"status": "flagged", "flags": []any{}}, nil)
	// Rules read related documents (the approval's event, its owner) from
	// the projection, so wait for it as any client of a fresh write would.
	must(200, alice, "GET", fmt.Sprintf("events/e1?minVersion=%.0f", flagged["version"]), nil, nil)

	// Flagged: the publisher and the agents are refused.
	must(403, pub, "PATCH", pubPath, publish, nil)
	must(403, chk, "PATCH", "events/e1?updateMask=published", map[string]any{"published": true}, nil)
	// A made-up approval id does not help.
	must(403, pub, "PATCH", pubPath, publish, &dataapi.Cause{ApprovalID: "forged"})

	// The owner cannot approve her own event; agents cannot approve at all.
	must(403, alice, "POST", "approvals/a0", map[string]any{"event": "e1", "decision": "granted", "approver": "alice"}, nil)
	must(403, ext, "POST", "approvals/a0", map[string]any{"event": "e1", "decision": "granted", "approver": "alice"}, nil)

	// A denial is recorded but does not unlock anything.
	must(201, carol, "POST", "approvals/d1", map[string]any{"event": "e1", "decision": "denied", "approver": "carol"}, nil)
	den, _, _, _ := s.log.Current(ctx, "approvals/d1")
	if den.Type != event.ApprovalDenied {
		t.Fatalf("denial event: %s", den.Type)
	}
	must(403, pub, "PATCH", pubPath, publish, &dataapi.Cause{ApprovalID: "d1"})

	// Carol approves. The write is an approval.v1.granted event naming itself.
	must(201, carol, "POST", "approvals/a1", map[string]any{"event": "e1", "decision": "granted", "approver": "carol"}, nil)
	ap, _, _, err := s.log.Current(ctx, "approvals/a1")
	if err != nil || ap.Type != event.ApprovalGranted || ap.ApprovalID != "a1" || ap.AuthID != "carol" {
		t.Fatalf("approval event: %+v %v", ap, err)
	}

	// The publisher reacts to the approval event: same chain, approval named.
	must(200, pub, "GET", "approvals/a1?minVersion="+ap.Sequence, nil, nil)
	cause := dataapi.CauseOf(ap)
	must(200, pub, "PATCH", pubPath, publish, &cause)
	ev, _, _, _ := s.log.Current(ctx, "events/e1")
	if ev.ApprovalID != "a1" || ev.CausationID != ap.ID || ev.AuthType != event.AuthWorkload {
		t.Fatalf("publish event: %+v", ev)
	}
	// Agents never publish, approval or not.
	must(403, chk, "PATCH", "events/e1?updateMask=published", map[string]any{"published": false}, &cause)
}
