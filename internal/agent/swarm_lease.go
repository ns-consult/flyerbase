package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/modelgw"
)

// Leases (#350). A claim lasts for its role's lease from the last
// heartbeat, and never past the role's maxHold from when it was claimed.
// A lapsed claim goes back to open, keeping the attempt: the console's run
// controller sweeps lapsed claims so members are woken to claim again, and
// a member taking a lapsed task over records the attempt itself. The
// lead's claim on a goal does not lapse: the run's budget, rounds and stop
// bound it.

// ToolSwarmHeartbeat extends a claim the member holds.
const ToolSwarmHeartbeat = "swarm.heartbeat"

// Lapsed says whether a claimed task's claim has run out at now, and why.
// Tasks that are not claimed, and goals held by a lead, never lapse.
func Lapsed(sw *v1alpha1.Swarm, doc map[string]any, now time.Time) (bool, string) {
	c, _ := doc["claim"].(map[string]any)
	role, _ := doc["role"].(string)
	if doc["status"] != BoardClaimed || c == nil || role == v1alpha1.RoleLead {
		return false, ""
	}
	if at, err := time.Parse(time.RFC3339, fmt.Sprint(c["claimedAt"])); err == nil && !now.Before(at.Add(sw.MaxHold(role))) {
		return true, fmt.Sprintf("held for the role's maximum of %s", sw.MaxHold(role))
	}
	if exp, err := time.Parse(time.RFC3339, fmt.Sprint(c["expiresAt"])); err == nil && !now.Before(exp) {
		return true, "no heartbeat within the lease"
	}
	return false, ""
}

// LapseFields are the fields that put a lapsed task back to open with the
// attempt kept.
func LapseFields(doc map[string]any, reason string, now time.Time) map[string]any {
	tries := append(anyList(doc["attempts"]), map[string]any{"claim": doc["claim"], "lapsed": reason, "at": now.UTC().Format(time.RFC3339)})
	return map[string]any{"status": BoardOpen, "claim": nil, "attempts": tries}
}

// expiry is when a claim made or renewed at now runs out: a lease from
// now, but no later than the maximum hold from claimedAt.
func (b board) expiry(role string, claimedAt, now time.Time) time.Time {
	exp := now.Add(b.sw.Lease(role))
	if hold := claimedAt.Add(b.sw.MaxHold(role)); exp.After(hold) && role != v1alpha1.RoleLead {
		exp = hold
	}
	return exp
}

func (b board) heartbeat() Tool {
	return Tool{
		Writes: true,
		Def: modelgw.Tool{Name: toolName(ToolSwarmHeartbeat),
			Description: "Keep a task you claimed: renews your claim for another lease. Call it while you work on a long task; without it the claim lapses at expiresAt and the task goes back to open. No claim lasts past its role's maximum hold.",
			InputSchema: schema(`{"type":"object","properties":{"id":{"type":"string"}},"required":["id"]}`)},
		Run: func(ctx context.Context, env Env, _ string, in json.RawMessage) (any, error) {
			var a struct{ ID string }
			if err := json.Unmarshal(in, &a); err != nil {
				return nil, err
			}
			var err error
			for attempt := 1; attempt <= claimAttempts; attempt++ {
				var res map[string]any
				if res, err = b.tryHeartbeat(ctx, env, a.ID); res != nil {
					return res, nil
				}
				if isAPIErr(err) {
					return nil, err
				}
				if err := pause(ctx, attempt); err != nil {
					return nil, err
				}
			}
			return nil, err
		},
	}
}

// isAPIErr reports a final refusal: an API error other than not found,
// which may be a read that trails the log.
func isAPIErr(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && !notFound(err)
}

func (b board) tryHeartbeat(ctx context.Context, env Env, id string) (map[string]any, error) {
	p, doc, version, err := b.task(ctx, env, id)
	if err != nil {
		return nil, err
	}
	c, _ := doc["claim"].(map[string]any)
	if doc["status"] != BoardClaimed || c == nil || c["agent"] != b.member.Agent {
		return nil, fmt.Errorf("task %s is not claimed by you", p) // may be a stale read
	}
	now := b.now().UTC()
	if lapsed, why := Lapsed(b.sw, doc, now); lapsed {
		return nil, apiErr(fmt.Errorf("your claim on %s lapsed (%s): claim it again if it is still open", p, why))
	}
	role, _ := doc["role"].(string)
	claimedAt, err := time.Parse(time.RFC3339, fmt.Sprint(c["claimedAt"]))
	if err != nil {
		claimedAt = now // a claim from before heartbeats: the hold starts now
	}
	exp := b.expiry(role, claimedAt, now)
	next := map[string]any{}
	for k, v := range c {
		next[k] = v
	}
	next["expiresAt"], next["claimedAt"], next["heartbeatAt"] = exp.Format(time.RFC3339), claimedAt.Format(time.RFC3339), now.Format(time.RFC3339)
	ok, err := b.patchIf(ctx, env, p, version, map[string]any{"claim": next})
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("task %s changed during the heartbeat", p)
	}
	return map[string]any{"renewed": true, "path": p, "expiresAt": exp.Format(time.RFC3339),
		"holdEndsAt": claimedAt.Add(b.sw.MaxHold(role)).Format(time.RFC3339)}, nil
}
