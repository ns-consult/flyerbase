package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"regexp"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/modelgw"
)

// DefaultApprovals is the collection approvals are read from when the
// runtime names none.
const DefaultApprovals = "approvals"

// Approval is an approval document of a tool call, in the approvals
// collection. A person with the right to approve creates it (who may is up
// to the rules); the Data API commits it as approval.v1.granted or
// approval.v1.denied with its own id as approvalid, and a trigger on that
// event starts the session that may make the call.
type Approval struct {
	Decision string `json:"decision"`
	Agent    string `json:"agent"`
	Tool     string `json:"tool"`
	// Input, when set, is the only input the call may use.
	Input any `json:"input,omitempty"`
}

// ApprovalRequest is the payload of approval.v1.requested: a call the
// runtime did not make because it needs a person's approval.
type ApprovalRequest struct {
	Session string          `json:"session"`
	CallID  string          `json:"callId"`
	Agent   string          `json:"agent"`
	Tool    string          `json:"tool"`
	Input   json.RawMessage `json:"input,omitempty"`
	Reason  string          `json:"reason"`
}

var approvalID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// errNeedsApproval is what the model sees for a call that did not run: it
// is told why, and that a request was recorded, so it does not retry.
type errNeedsApproval struct{ reason string }

func (e errNeedsApproval) Error() string {
	return "this tool needs a person's approval (" + e.reason + "). The call was not made; a request for approval was recorded. " +
		"Do not retry it in this session: it can run once an approver grants it."
}

// approved checks that the session runs under a granted approval of
// exactly this call: the trigger names an approval, and that document,
// read with the session's own credentials, is granted, for this agent,
// for this tool and, if it names one, for this input. A call without one
// is not made, and an approval.v1.requested event records what was asked.
// A shadow session never requests.
func (rt *Runtime) approved(ctx context.Context, env Env, use modelgw.Part) error {
	reason, err := rt.checkApproval(ctx, env, use)
	if err != nil {
		return err
	}
	if reason == "" {
		return nil
	}
	if !rt.Shadow {
		rt.publish(ctx, env.Session, event.ApprovalRequested, "approval-"+use.ID, ApprovalRequest{
			Session: env.Session.ID, CallID: use.ID, Agent: rt.name(), Tool: use.Name, Input: use.Input, Reason: reason})
	}
	return errNeedsApproval{reason}
}

// checkApproval returns why the call is not approved, or "" if it is. An
// error means the approval could not be read at all.
func (rt *Runtime) checkApproval(ctx context.Context, env Env, use modelgw.Part) (string, error) {
	id := env.Session.Trigger.ApprovalID
	if id == "" {
		return "no approval for this session", nil
	}
	if !approvalID.MatchString(id) {
		return "the session's approval id is malformed", nil
	}
	coll := rt.Approvals
	if coll == "" {
		coll = DefaultApprovals
	}
	var doc struct {
		Data Approval `json:"data"`
	}
	err := env.data().do(ctx, http.MethodGet, "/v1/documents/"+coll+"/"+id, nil, &doc)
	switch st := StatusOf(err); {
	case st == http.StatusNotFound || st == http.StatusForbidden:
		// A made-up id, or one this agent may not read, approves nothing.
		return "approval " + id + " was not found", nil
	case err != nil:
		return "", fmt.Errorf("could not read approval %s: %w", id, err)
	}
	a := doc.Data
	switch {
	case a.Decision != "granted":
		return fmt.Sprintf("approval %s is not granted", id), nil
	case a.Agent != rt.name():
		return fmt.Sprintf("approval %s is for agent %q", id, a.Agent), nil
	case a.Tool != use.Name:
		return fmt.Sprintf("approval %s is for tool %q", id, a.Tool), nil
	case a.Input != nil && !sameJSON(a.Input, use.Input):
		return fmt.Sprintf("approval %s is for other input", id), nil
	}
	return "", nil
}

// sameJSON compares a decoded value with raw JSON by value, so key order
// and spacing do not matter.
func sameJSON(want any, raw json.RawMessage) bool {
	if len(raw) == 0 {
		raw = json.RawMessage(`{}`)
	}
	var got any
	if err := json.Unmarshal(raw, &got); err != nil {
		return false
	}
	return reflect.DeepEqual(want, got)
}
