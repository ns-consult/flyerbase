package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/modelgw"
)

// HeldTask is the swarm board task a session holds: the one its latest
// successful swarm.claim took and that it has not completed or released.
// The runtime tags the session's model calls with it, so the model
// gateway counts them on the task and refuses them past its cap
// (issue #351). A lead's goal is not a held task: its cap is the run's.
type HeldTask struct {
	ID      string
	Attempt int
	// MaxTokens is the brief's cap, 0 for none.
	MaxTokens int
	// Tokens is what this attempt has spent, as the gateway counted it.
	Tokens int
}

// heldTask works out the held task from the committed steps alone, so a
// resumed session tags its calls as the first run did.
func (rt *Runtime) heldTask(steps []Step) *HeldTask {
	if rt.Swarm == nil {
		return nil
	}
	var held *HeldTask
	for _, st := range steps {
		if held != nil && st.Task != nil && st.Task.ID == held.ID && st.Task.Attempt == held.Attempt {
			held.Tokens = st.Task.Tokens
		}
		uses := map[string]modelgw.Part{}
		for _, p := range st.Content {
			if p.Type == modelgw.ToolUse {
				uses[p.ID] = p
			}
		}
		for _, r := range st.Results {
			use, ok := uses[r.ID]
			if !ok || r.IsError {
				continue
			}
			switch use.Name {
			case toolName(ToolSwarmClaim):
				var out struct {
					Claimed   bool
					ID, Role  string
					Attempt   int
					MaxTokens int
				}
				if json.Unmarshal([]byte(r.Text), &out) == nil && out.Claimed && out.ID != "" && out.Role != v1alpha1.RoleLead {
					held = &HeldTask{ID: out.ID, Attempt: max(out.Attempt, 1), MaxTokens: out.MaxTokens}
				}
			case toolName(ToolSwarmComplete), toolName(ToolSwarmRelease):
				var in struct{ ID string }
				if held != nil && json.Unmarshal(use.Input, &in) == nil && in.ID == held.ID {
					held = nil
				}
			}
		}
	}
	return held
}

// releaseSpent hands back a task whose cap refused the session's call,
// with reason too_big, so the lead can split or drop it instead of the
// task sitting claimed until its lease runs out. The release goes through
// the member's own swarm.release grant; without one the lease decides.
func (rt *Runtime) releaseSpent(ctx context.Context, env Env, held *HeldTask, refusal error) {
	for _, t := range rt.Tools {
		if t.Def.Name != toolName(ToolSwarmRelease) {
			continue
		}
		in, _ := json.Marshal(map[string]any{"id": held.ID, "reason": "too_big",
			"details": fmt.Sprintf("the runtime released it: the model gateway refused more calls for it (%v)", refusal)})
		env.Task = held
		if _, err := t.Run(ctx, env, "cap-"+held.ID, in); err != nil {
			slog.WarnContext(ctx, "task over its token cap not released", "task", held.ID, "err", err)
		}
		return
	}
}
