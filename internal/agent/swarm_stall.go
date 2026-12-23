package agent

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
)

// The stall counter (#349). Each planned task that ends a try moves its
// goal's count: verified work (or done work, when verification is not
// required per task) resets it, a rejection or a release adds one. At
// spec.lead.maxStalls the goal's open tasks pause and the goal is marked
// stalled, which wakes the lead through its board trigger; its next
// swarm.plan is the replan, resuming the paused tasks it keeps and
// canceling the rest.

// Board statuses the stall counter uses.
const (
	// BoardPaused is an open task held back while its goal is stalled.
	BoardPaused = "paused"
	// BoardCanceled is a paused task the lead's replan dropped.
	BoardCanceled = "canceled"
)

// progress moves the stall count of a planned task's goal. advanced is
// whether the task's try counts as progress. It returns whether this
// call stalled the goal. The task's own write, w, has already happened, so
// a failure here is logged, not returned to the member, and every read of
// the task here waits for that write.
func (b board) progress(ctx context.Context, env Env, task map[string]any, advanced bool, w wrote) bool {
	parent, _ := task["parent"].(string)
	l := b.sw.Spec.Lead
	if l == nil || parent == "" {
		return false
	}
	for attempt := 1; attempt <= claimAttempts; attempt++ {
		p, goal, version, err := b.task(ctx, env, parent)
		if err != nil {
			slog.Warn("swarm stall count: read goal", "goal", parent, "err", err)
			return false
		}
		if goal["status"] != BoardClaimed && goal["status"] != BoardOpen {
			return false // the goal is over
		}
		stalls := num(goal["stalls"]) + 1
		if advanced {
			stalls = 0
		}
		fields := map[string]any{"stalls": stalls}
		stalled := !advanced && stalls >= l.Stalls() && goal["stalled"] != true
		if advanced && goal["stalled"] == true {
			delete(fields, "stalls") // work that finishes during a stall does not end it: the replan does
		}
		if stalled {
			fields["stalled"] = true
			fields["stalledAt"] = b.now().UTC().Format(time.RFC3339)
			fields["setbacks"] = b.setbacks(ctx, env, goal, w)
		}
		if len(fields) == 0 {
			return false
		}
		ok, err := b.patchIf(ctx, env, p, version, fields)
		if err != nil {
			slog.Warn("swarm stall count: write goal", "goal", p, "err", err)
			return false
		}
		if ok {
			if stalled {
				b.pauseOpen(ctx, env, strs(goal["tasks"]), w)
			}
			return stalled
		}
		if pause(ctx, attempt) != nil {
			return false
		}
	}
	return false
}

// pauseOpen pauses the open tasks among ids. A task claimed in the
// meantime keeps going: its claimant is already working on it.
func (b board) pauseOpen(ctx context.Context, env Env, ids []string, w wrote) {
	b.setStatus(ctx, env, ids, BoardOpen, BoardPaused, w)
}

// setStatus moves each task among ids that is in status from to to,
// reading the task that w wrote at that write's version.
func (b board) setStatus(ctx context.Context, env Env, ids []string, from, to string, w wrote) {
	for _, id := range ids {
		var at uint64
		if p, err := b.path(id); err == nil {
			at = w.at(p)
		}
		for attempt := 1; attempt <= claimAttempts; attempt++ {
			p, t, version, err := b.taskAt(ctx, env, id, at)
			if err != nil || t["status"] != from {
				break
			}
			if ok, err := b.patchIf(ctx, env, p, version, map[string]any{"status": to}); ok || err != nil {
				break
			}
			if pause(ctx, attempt) != nil {
				return
			}
		}
	}
}

// setbacks summarizes a stalled goal's tasks for the lead's replan: what
// was tried, why it was rejected or released, and what is paused.
func (b board) setbacks(ctx context.Context, env Env, goal map[string]any, w wrote) []map[string]any {
	var out []map[string]any
	for _, id := range strs(goal["tasks"]) {
		var at uint64
		if p, err := b.path(id); err == nil {
			at = w.at(p)
		}
		_, t, _, err := b.taskAt(ctx, env, id, at)
		if err != nil {
			continue
		}
		e := map[string]any{"id": id, "status": t["status"], "attempts": len(anyList(t["attempts"]))}
		if v, ok := t["verification"].(map[string]any); ok && v["verdict"] == BoardRejected {
			e["findings"] = v["findings"]
		}
		if a := anyList(t["attempts"]); len(a) > 0 {
			if last, ok := a[len(a)-1].(map[string]any); ok {
				if v, ok := last["verification"].(map[string]any); ok {
					e["findings"] = v["findings"]
				}
			}
		}
		if r, ok := t["release"].(map[string]any); ok {
			e["released"] = fmt.Sprintf("%v: %v", r["reason"], r["details"])
		}
		if e["findings"] != nil || e["released"] != nil || t["status"] == BoardPaused {
			out = append(out, e)
		}
	}
	return out
}

// resume settles a stalled goal's paused tasks after a replan: those the
// lead keeps open again, the rest are canceled.
func (b board) resume(ctx context.Context, env Env, goal map[string]any, keep []string) {
	var back, drop []string
	for _, id := range strs(goal["tasks"]) {
		if slices.Contains(keep, id) {
			back = append(back, id)
		} else {
			drop = append(drop, id)
		}
	}
	b.setStatus(ctx, env, back, BoardPaused, BoardOpen, wrote{})
	b.setStatus(ctx, env, drop, BoardPaused, BoardCanceled, wrote{})
}

// stallNote is what the plan tool tells the lead about a stalled goal.
func stallNote(l *v1alpha1.SwarmLead) string {
	return fmt.Sprintf("After %d setbacks in a row the goal stalls: its open tasks pause and you are woken to replan. Read the setbacks in swarm.plan's answer or on the goal, rewrite the plan, and list in resume the paused tasks to keep; the rest are canceled.", l.Stalls())
}
