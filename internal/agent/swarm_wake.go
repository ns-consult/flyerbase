package agent

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/event"
)

// boardWake decides, before any model call, whether a write to the board
// is work for this member of a swarm with a lead. Every member's trigger
// sees every board write, and most of them (claims, heartbeats, other
// roles' tasks) are nothing for it to do: asking the model to find that out
// costs a session each time. It answers why the write is skipped (empty
// starts the session) and, when the work is a task other than the one
// written, a note naming it for the first message.
//
// A member wakes for:
//   - the lead: an open goal, its own goal once it stalls, and a planned
//     task settling when it was the last one its goal waited on;
//   - a worker: an open task for one of its roles that waits on nothing,
//     and a task finishing that an open task of its roles waited on;
//   - the verifier: done work it checks (tasks per task, goals per goal).
//
// Swarms without a lead keep waking for every board write.
func (rt *Runtime) boardWake(ctx context.Context, env Env, e *event.Event) (skip, note string, err error) {
	sw := rt.Swarm
	if sw == nil || sw.Spec.Lead == nil || !strings.HasPrefix(e.Type, event.TypePrefix+"document.") {
		return "", "", nil
	}
	id, ok := strings.CutPrefix(e.Subject, "documents/"+sw.Spec.Board.Collection+"/")
	if !ok || strings.Contains(id, "/") {
		return "", "", nil
	}
	var d event.DocumentData
	if err := json.Unmarshal(e.Data, &d); err != nil || d.New == nil {
		return "not a board write to act on", "", nil
	}
	me := rt.name()
	m, _ := sw.Member(me)
	// Tasks can settle at the same moment. With strong reads the last of
	// their events sees them all, so somebody always wakes for what's next.
	b := board{sw: sw, member: m, mine: sw.RolesOf(me), strong: true}
	doc, status := d.New, d.New["status"]
	isLead := sw.Spec.Lead.Agent == me
	v := sw.Spec.Verify
	isVerifier := v != nil && v.Agent == me

	if doc["role"] == v1alpha1.RoleLead {
		switch {
		case isLead && status == BoardOpen:
			return "", "", nil
		case isLead && status == BoardClaimed && doc["stalled"] == true && claimer(doc) == me:
			return "", "", nil
		case isVerifier && v.VerifyPer() == v1alpha1.VerifyGoal && status == BoardDone:
			return "", "", nil
		}
		return "nothing to do on this goal", "", nil
	}

	parent, _ := doc["parent"].(string)
	if isVerifier && v.VerifyPer() == v1alpha1.VerifyTask && status == BoardDone && parent != "" {
		return "", "", nil
	}
	if role, _ := doc["role"].(string); status == BoardOpen && slices.Contains(m.Roles, role) {
		why, err := b.waiting(ctx, env, doc)
		return why, "", err
	}
	if parent == "" || !b.settled(status) {
		return "nothing to do on this task", "", nil
	}
	_, goal, _, err := b.task(ctx, env, parent)
	if notFound(err) {
		return "its goal is gone", "", nil
	}
	if err != nil {
		return "", "", err
	}
	if isLead && goal["status"] == BoardClaimed && claimer(goal) == me {
		why, err := b.unfinished(ctx, env, goal)
		if err != nil || why == "" {
			return "", "Every task planned for goal " + parent + " has ended: complete or replan it.", err
		}
	}
	if len(m.Roles) > 0 && b.finished(status) {
		var ready []string
		for _, t := range strs(goal["tasks"]) {
			if t == id {
				continue
			}
			_, next, _, err := b.task(ctx, env, t)
			if notFound(err) {
				continue
			}
			if err != nil {
				return "", "", err
			}
			role, _ := next["role"].(string)
			if next["status"] != BoardOpen || !slices.Contains(m.Roles, role) || !slices.Contains(strs(next["dependsOn"]), id) {
				continue
			}
			why, err := b.waiting(ctx, env, next)
			if err != nil {
				return "", "", err
			}
			if why == "" {
				ready = append(ready, t)
			}
		}
		if len(ready) > 0 {
			return "", "These tasks no longer wait on anything: " + strings.Join(ready, ", ") + ". Claim and finish each in turn.", nil
		}
	}
	return "nothing to do on this task", "", nil
}

// settled reports whether a task's try has ended one way or another.
func (b board) settled(status any) bool {
	return b.finished(status) || slices.Contains([]any{BoardRejected, BoardReleased, BoardPaused, BoardCanceled}, status)
}

func claimer(doc map[string]any) string {
	c, _ := doc["claim"].(map[string]any)
	a, _ := c["agent"].(string)
	return a
}
