package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/modelgw"
)

// A lead's plan and a verifier's verdict (ADR-0015). The lead claims each
// run's goal (role lead), posts typed task briefs for the roles with
// swarm.plan and completes the goal once the tasks are finished. The
// verifier never claims: it reads done work and records a verdict with a
// conditional write, so two verifier sessions cannot both decide.

// apiErr marks a refusal as final, so tools that retry stale reads do not
// retry it.
func apiErr(err error) error {
	var ae *APIError
	if errors.As(err, &ae) {
		return err
	}
	return &APIError{Status: http.StatusUnprocessableEntity, Msg: err.Error()}
}

// Brief is a planned task: what to do, what to hand back and what not to
// touch. Output, when set, is a JSON Schema the result must match.
type Brief struct {
	ID         string         `json:"id,omitempty"`
	Role       string         `json:"role"`
	Objective  string         `json:"objective"`
	Output     map[string]any `json:"output,omitempty"`
	Boundaries string         `json:"boundaries,omitempty"`
	DependsOn  []string       `json:"dependsOn,omitempty"`
	Data       map[string]any `json:"data,omitempty"`
	// MaxTokens caps what one attempt at the task may spend on model
	// calls; the gateway holds it to the swarm's taskTokens at most.
	MaxTokens int `json:"maxTokens,omitempty"`
	// Check names a shared problem's task whose platform verdict decides
	// this one: the result names the hand-in, and verified needs the
	// checker's passing verdict on it.
	Check *BriefCheck `json:"check,omitempty"`
}

func pause(ctx context.Context, attempt int) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(time.Duration(attempt) * claimBackoff):
		return nil
	}
}

func strs(v any) []string {
	var out []string
	if l, ok := v.([]any); ok {
		for _, x := range l {
			if s, ok := x.(string); ok {
				out = append(out, s)
			}
		}
	}
	return out
}

func num(v any) int {
	f, _ := v.(float64)
	return int(f)
}

func (b board) plan() Tool {
	l := b.sw.Spec.Lead
	return Tool{
		Writes: true,
		Def: modelgw.Tool{Name: toolName(ToolSwarmPlan),
			Description: fmt.Sprintf("Split a goal you claimed into tasks for the swarm's roles (%v). Give each task one objective, the output it must hand back as a JSON Schema, what it must not touch, and the ids of tasks it waits for. At most %d tasks and %d plans per goal; plan again only to replace rejected or released work. Complete the goal with swarm.complete once its tasks are finished. Keep your ledger current each round. "+stallNote(l), b.roles(), l.Tasks(), l.Rounds()),
			InputSchema: schema(`{"type":"object","properties":{"goal":{"type":"string","description":"The goal's board id"},"resume":{"type":"array","items":{"type":"string"},"description":"When the goal is stalled: ids of paused tasks to keep; the other paused tasks are canceled"},"tasks":{"type":"array","items":{"type":"object","properties":{"id":{"type":"string","description":"Optional board id, so other tasks can depend on it"},"role":{"type":"string"},"objective":{"type":"string"},"output":{"type":"object","description":"JSON Schema the result must match"},"boundaries":{"type":"string"},"dependsOn":{"type":"array","items":{"type":"string"}},"data":{"type":"object"},"maxTokens":{"type":"integer","minimum":1,"description":"Optional cap on the tokens one attempt at the task may spend; the swarm's own cap still applies"},"check":{"type":"object","description":"Optional: the shared problem's task whose platform verdict decides this one. The worker hands in there and names the hand-in in its result as handin; the work can't be verified without the checker's passing verdict","properties":{"problem":{"type":"string"},"task":{"type":"string"}},"required":["problem","task"]}},"required":["role","objective"]}},"ledger":{"type":"object","description":"Your plan ledger, kept on the goal for people and later rounds: facts, the bet you are making, lines of work, what is ruled out, dated decisions","properties":{"facts":{"type":"array","items":{"type":"string"}},"bet":{"type":"string"},"ruledOut":{"type":"array","items":{"type":"string"}},"decisions":{"type":"array","items":{"type":"string"}}}}},"required":["goal","tasks"]}`)},
		Run: func(ctx context.Context, env Env, callID string, in json.RawMessage) (any, error) {
			var a struct {
				Goal   string
				Tasks  []Brief
				Resume []string
				Ledger map[string]any
			}
			if err := json.Unmarshal(in, &a); err != nil {
				return nil, err
			}
			if len(a.Tasks) == 0 && len(a.Resume) == 0 {
				return nil, apiErr(errors.New("a plan needs at least one task, or paused tasks to resume"))
			}
			if err := b.checkBriefs(callID, a.Goal, a.Tasks); err != nil {
				return nil, apiErr(err)
			}
			// Reserve the round on the goal first, on condition of the
			// version read, so two lead sessions cannot both plan past the caps.
			var p string
			for attempt := 1; ; attempt++ {
				var doc map[string]any
				var version uint64
				var err error
				if p, doc, version, err = b.task(ctx, env, a.Goal); err != nil {
					return nil, err
				}
				if err := b.canPlan(p, doc, a.Tasks); err != nil {
					// The read may trail the claim or an earlier plan: read
					// again before refusing.
					if attempt == claimAttempts {
						return nil, apiErr(err)
					}
					if err := pause(ctx, attempt); err != nil {
						return nil, err
					}
					continue
				}
				ids := strs(doc["tasks"])
				for _, t := range a.Tasks {
					if !slices.Contains(ids, t.ID) {
						ids = append(ids, t.ID)
					}
				}
				fields := map[string]any{"tasks": ids, "rounds": num(doc["rounds"]) + 1}
				if a.Ledger != nil {
					fields["ledger"] = a.Ledger
				}
				stalled := doc["stalled"] == true
				if stalled {
					// This plan is the replan: the count starts again.
					fields["stalled"], fields["stalls"] = false, 0
				} else if len(a.Resume) > 0 {
					return nil, apiErr(fmt.Errorf("goal %s is not stalled: there is nothing paused to resume", p))
				}
				ok, err := b.patchIf(ctx, env, p, version, fields)
				if err != nil {
					return nil, err
				}
				if ok {
					if stalled {
						b.resume(ctx, env, doc, a.Resume)
					}
					break
				}
				if attempt == claimAttempts {
					return nil, apiErr(fmt.Errorf("goal %s kept changing while planning; read it again", p))
				}
				if err := pause(ctx, attempt); err != nil {
					return nil, err
				}
			}
			var posted []string
			for _, t := range a.Tasks {
				tp, _ := b.path(t.ID)
				doc := map[string]any{
					"topic": t.Objective, "role": t.Role, "status": BoardOpen, "parent": a.Goal,
					"author": b.member.Agent, "postedAt": b.now().UTC().Format(time.RFC3339),
					"brief": map[string]any{"objective": t.Objective, "output": t.Output, "boundaries": t.Boundaries},
					"data":  t.Data,
				}
				if t.MaxTokens > 0 {
					doc["brief"].(map[string]any)["maxTokens"] = t.MaxTokens
				}
				if t.Check != nil {
					doc["brief"].(map[string]any)["check"] = map[string]any{"problem": t.Check.Problem, "task": t.Check.Task}
				}
				if len(t.DependsOn) > 0 {
					doc["dependsOn"] = t.DependsOn
				}
				err := env.data().do(ctx, http.MethodPost, "/v1/documents/"+tp, doc, nil)
				var ae *APIError
				if err != nil && (!errors.As(err, &ae) || ae.Status != http.StatusConflict) {
					// A conflict is a retry of this step: the task is already there.
					return nil, err
				}
				posted = append(posted, tp)
			}
			return map[string]any{"planned": posted, "goal": p}, nil
		},
	}
}

// checkBriefs fills in missing ids and checks the briefs on their own.
func (b board) checkBriefs(callID, goal string, ts []Brief) error {
	seen := map[string]bool{}
	for i := range ts {
		t := &ts[i]
		if t.ID == "" {
			h := sha256.Sum256(fmt.Appendf(nil, "%s/%d", callID, i))
			t.ID = goal + "-" + hex.EncodeToString(h[:4])
			if len(t.ID) > 100 {
				t.ID = t.ID[len(t.ID)-100:]
			}
		}
		if _, err := b.path(t.ID); err != nil {
			return err
		}
		if seen[t.ID] || t.ID == goal {
			return fmt.Errorf("task id %s is used twice", t.ID)
		}
		seen[t.ID] = true
		if !slices.Contains(b.roles(), t.Role) {
			return fmt.Errorf("task %s: role %q is not one of the swarm's roles %v", t.ID, t.Role, b.roles())
		}
		if strings.TrimSpace(t.Objective) == "" {
			return fmt.Errorf("task %s needs an objective", t.ID)
		}
		if t.MaxTokens < 0 {
			return fmt.Errorf("task %s: maxTokens must not be negative", t.ID)
		}
		if t.Check != nil {
			if err := t.Check.validate(); err != nil {
				return fmt.Errorf("task %s: %w", t.ID, err)
			}
		}
		if t.Output != nil {
			if _, err := resolve(t.Output); err != nil {
				return fmt.Errorf("task %s: output is not a JSON Schema: %w", t.ID, err)
			}
		}
		for _, d := range t.DependsOn {
			if _, err := b.path(d); err != nil || d == t.ID {
				return fmt.Errorf("task %s cannot depend on %q", t.ID, d)
			}
		}
	}
	return nil
}

// canPlan checks the goal and the lead's caps.
func (b board) canPlan(p string, goal map[string]any, ts []Brief) error {
	l := b.sw.Spec.Lead
	c, _ := goal["claim"].(map[string]any)
	if goal["role"] != v1alpha1.RoleLead {
		return fmt.Errorf("%s is not a goal", p)
	}
	if goal["status"] != BoardClaimed || c == nil || c["agent"] != b.member.Agent {
		return fmt.Errorf("goal %s is %v: claim it first", p, goal["status"])
	}
	if r := num(goal["rounds"]); r >= l.Rounds() {
		return fmt.Errorf("goal %s has had %d plans, the most spec.lead.maxRounds allows: complete it with what is finished", p, r)
	}
	ids := strs(goal["tasks"])
	n := len(ids)
	for _, t := range ts {
		if !slices.Contains(ids, t.ID) {
			n++
		}
	}
	if n > l.Tasks() {
		return fmt.Errorf("goal %s would have %d tasks, more than spec.lead.maxTasks %d", p, n, l.Tasks())
	}
	return nil
}

// waiting says why a task cannot be claimed yet: a task it depends on is
// not finished. Empty means it can be.
func (b board) waiting(ctx context.Context, env Env, doc map[string]any) (string, error) {
	for _, d := range strs(doc["dependsOn"]) {
		_, dep, _, err := b.task(ctx, env, d)
		if notFound(err) {
			return fmt.Sprintf("waiting for task %s, which is not on the board yet", d), nil
		}
		if err != nil {
			return "", err
		}
		if !b.finished(dep["status"]) {
			return fmt.Sprintf("waiting for task %s, which is %v", d, dep["status"]), nil
		}
	}
	return "", nil
}

// strict is whether tasks count only once verified.
func (b board) strict() bool {
	v := b.sw.Spec.Verify
	return v != nil && v.Required && v.VerifyPer() == v1alpha1.VerifyTask
}

// finished reports whether a task's status lets work that waits on it go on.
func (b board) finished(status any) bool {
	return status == BoardVerified || (status == BoardDone && !b.strict())
}

// unfinished says why the lead cannot complete its goal yet. Empty means
// it can: every planned task is finished, rejected, released, or paused
// or canceled by a stall.
func (b board) unfinished(ctx context.Context, env Env, goal map[string]any) (string, error) {
	ids := strs(goal["tasks"])
	if len(ids) == 0 {
		return "no tasks were planned: use swarm.plan first", nil
	}
	var left []string
	for _, id := range ids {
		_, t, _, err := b.task(ctx, env, id)
		if err != nil && !notFound(err) {
			return "", err
		}
		if st := t["status"]; err != nil || (!b.finished(st) && !slices.Contains([]any{BoardRejected, BoardReleased, BoardPaused, BoardCanceled}, st)) {
			left = append(left, fmt.Sprintf("%s is %v", id, statusOr(t, "missing")))
		}
	}
	if len(left) > 0 {
		return "tasks not finished: " + strings.Join(left, ", "), nil
	}
	return "", nil
}

func statusOr(doc map[string]any, def string) any {
	if s, ok := doc["status"]; ok {
		return s
	}
	return def
}

func resolve(s map[string]any) (*jsonschema.Resolved, error) {
	raw, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	var sc jsonschema.Schema
	if err := json.Unmarshal(raw, &sc); err != nil {
		return nil, err
	}
	return sc.Resolve(nil)
}

// checkOutput checks a result against the task brief's output schema.
func checkOutput(doc, result map[string]any) error {
	br, _ := doc["brief"].(map[string]any)
	out, _ := br["output"].(map[string]any)
	if out == nil {
		return nil
	}
	rs, err := resolve(out)
	if err != nil {
		return fmt.Errorf("its output schema does not resolve: %w", err)
	}
	// Validate the JSON form, as the board stores it.
	raw, _ := json.Marshal(result)
	var v any
	_ = json.Unmarshal(raw, &v)
	if err := rs.Validate(v); err != nil {
		return fmt.Errorf("the result does not match the brief's output schema: %w", err)
	}
	return nil
}

// Check is one executable check a verifier ran. A failed check gates:
// no verdict of verified goes past it (an LLM judge may add a rejection,
// never overturn a failed check).
type Check struct {
	Name   string `json:"name"`
	Passed bool   `json:"passed"`
	Output string `json:"output,omitempty"`
}

// Reasons a worker may release a task.
var releaseReasons = []string{"spec_seems_wrong", "needs_other_task", "too_big", "out_of_time", "other"}

func (b board) release() Tool {
	return Tool{
		Writes: true,
		Def: modelgw.Tool{Name: toolName(ToolSwarmRelease),
			Description: fmt.Sprintf("Hand back a task you claimed without a result, with a reason (%s) and details. Release instead of faking a result: if the brief, a test or a check looks wrong, use spec_seems_wrong and say why; never edit a check to pass. A release is not a failure: the lead decides what happens next.", strings.Join(releaseReasons, ", ")),
			InputSchema: schema(`{"type":"object","properties":{"id":{"type":"string"},"reason":{"type":"string","enum":["` + strings.Join(releaseReasons, `","`) + `"]},"details":{"type":"string"}},"required":["id","reason","details"]}`)},
		Run: func(ctx context.Context, env Env, _ string, in json.RawMessage) (any, error) {
			var a struct{ ID, Reason, Details string }
			if err := json.Unmarshal(in, &a); err != nil {
				return nil, err
			}
			if !slices.Contains(releaseReasons, a.Reason) {
				return nil, apiErr(fmt.Errorf("reason %q must be one of %v", a.Reason, releaseReasons))
			}
			var err error
			for attempt := 1; attempt <= claimAttempts; attempt++ {
				var p string
				var doc map[string]any
				var version uint64
				if p, doc, version, err = b.task(ctx, env, a.ID); err == nil {
					c, _ := doc["claim"].(map[string]any)
					if doc["status"] != BoardClaimed || c == nil || c["agent"] != b.member.Agent {
						err = fmt.Errorf("task %s is not claimed by you", p)
					} else {
						var ok bool
						fields := map[string]any{"status": BoardReleased,
							"release": map[string]any{"agent": b.member.Agent, "reason": a.Reason, "details": a.Details, "at": b.now().UTC().Format(time.RFC3339)}}
						spent(env, a.ID, fields)
						ok, err = b.patchIf(ctx, env, p, version, fields)
						if ok {
							return map[string]any{"released": true, "path": p, "stalled": b.progress(ctx, env, a.ID, doc, fields, false)}, nil
						}
						if err == nil {
							err = fmt.Errorf("task %s changed while releasing it", p)
						}
					}
				}
				var ae *APIError
				if errors.As(err, &ae) && !notFound(err) {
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

func (b board) verify() Tool {
	v := b.sw.Spec.Verify
	what := "goal results"
	if v.VerifyPer() == v1alpha1.VerifyTask {
		what = "tasks the lead planned"
	}
	return Tool{
		Writes: true,
		Def: modelgw.Tool{Name: toolName(ToolSwarmVerify),
			Description: fmt.Sprintf("Record your verdict on done work on the swarm's board (you check %s). Check the result against the objective and the brief's output before you decide; run executable checks where you can and report them in checks: your judgment may reject work whose checks pass, but never accept work whose checks fail. A task whose brief names a problem's task (check) also needs the platform's passing verdict on the hand-in its result names. verified accepts the work; rejected sends it back with your findings.", what),
			InputSchema: schema(`{"type":"object","properties":{"id":{"type":"string"},"verdict":{"type":"string","enum":["verified","rejected"]},"findings":{"type":"string","description":"What you checked and what is wrong, if anything"},"checks":{"type":"array","description":"Executable checks you ran, such as tests: a failed check means the work cannot be verified","items":{"type":"object","properties":{"name":{"type":"string"},"passed":{"type":"boolean"},"output":{"type":"string"}},"required":["name","passed"]}}},"required":["id","verdict","findings"]}`)},
		Run: func(ctx context.Context, env Env, _ string, in json.RawMessage) (any, error) {
			var a struct {
				ID, Verdict, Findings string
				Checks                []Check
			}
			if err := json.Unmarshal(in, &a); err != nil {
				return nil, err
			}
			if a.Verdict != BoardVerified && a.Verdict != BoardRejected {
				return nil, apiErr(fmt.Errorf("verdict %q must be verified or rejected", a.Verdict))
			}
			if a.Verdict == BoardVerified {
				for _, c := range a.Checks {
					if !c.Passed {
						return nil, apiErr(fmt.Errorf("check %s failed, so the work cannot be verified: reject it with the check's output as findings", c.Name))
					}
				}
			}
			var err error
			for attempt := 1; attempt <= claimAttempts; attempt++ {
				var res map[string]any
				if res, err = b.tryVerify(ctx, env, a.ID, a.Verdict, a.Findings, a.Checks); res != nil {
					return res, nil
				}
				var ae *APIError
				if errors.As(err, &ae) && !notFound(err) {
					return nil, err
				}
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(time.Duration(attempt) * claimBackoff):
				}
			}
			return nil, err
		},
	}
}

// tryVerify makes one attempt; like tryComplete, a non-API error may be a
// stale read and is retried.
func (b board) tryVerify(ctx context.Context, env Env, id, verdict, findings string, checks []Check) (map[string]any, error) {
	p, doc, version, err := b.task(ctx, env, id)
	if err != nil {
		return nil, err
	}
	goal := doc["run"] != nil
	switch per := b.sw.Spec.Verify.VerifyPer(); {
	case per == v1alpha1.VerifyGoal && !goal:
		return nil, apiErr(fmt.Errorf("%s is not a run's goal; this swarm verifies goals only", p))
	case per == v1alpha1.VerifyTask && doc["parent"] == nil:
		return nil, apiErr(fmt.Errorf("%s is not a planned task; this swarm verifies planned tasks only", p))
	}
	if c, _ := doc["claim"].(map[string]any); c != nil {
		// Independence goes by agent and by person: nobody verifies their
		// own work or the work of another agent acting for them.
		if c["agent"] == b.member.Agent {
			return nil, apiErr(fmt.Errorf("%s is your own work", p))
		}
		if env.Person != "" && c["onBehalfOf"] == env.Person {
			return nil, apiErr(fmt.Errorf("%s was done for %s, whom you act for: another person's agent must verify it", p, env.Person))
		}
	}
	switch doc["status"] {
	case BoardDone:
	case BoardVerified, BoardRejected:
		// Verdicts are final: a verified result cannot be judged again.
		return map[string]any{"recorded": false, "reason": fmt.Sprintf("%s is already %v", p, doc["status"])}, nil
	default:
		// Maybe the read trails the completion: read again.
		return nil, fmt.Errorf("%s is %v, not done", p, doc["status"])
	}
	if c := briefCheck(doc); c != nil && verdict == BoardVerified {
		// The checker decides tasks of a shared problem: a verifier can
		// reject work the platform passed, never accept work it didn't.
		result, _ := doc["result"].(map[string]any)
		if err := platformVerdict(ctx, env, p, c, result); err != nil {
			return nil, err
		}
	}
	// The verdict pins the version it judged, so anyone can re-run the
	// check against the same result.
	rec := map[string]any{"agent": b.member.Agent, "session": env.Session.ID, "verdict": verdict, "findings": findings,
		"at": b.now().UTC().Format(time.RFC3339), "version": version}
	if env.Person != "" {
		rec["onBehalfOf"] = env.Person
	}
	if len(checks) > 0 {
		rec["checks"] = checks
	}
	fields := map[string]any{"status": verdict, "verification": rec}
	reopened := false
	if verdict == BoardRejected && doc["parent"] != nil {
		// A rejected planned task goes back to open with the failed
		// attempt kept on it, until its attempts run out.
		try := map[string]any{"claim": doc["claim"], "result": doc["result"], "verification": rec}
		if doc["tokens"] != nil {
			try["tokens"] = doc["tokens"]
		}
		tries := append(anyList(doc["attempts"]), try)
		fields["attempts"] = tries
		if len(tries) < b.sw.Spec.Verify.Attempts() {
			fields["status"], fields["claim"], fields["result"], fields["tokens"] = BoardOpen, nil, nil, nil
			reopened = true
		}
	}
	ok, err := b.patchIf(ctx, env, p, version, fields)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("%s changed while verifying it; read it again", p)
	}
	stalled := false
	if doc["parent"] != nil {
		stalled = b.progress(ctx, env, id, doc, fields, verdict == BoardVerified)
	}
	return map[string]any{"recorded": true, "path": p, "status": fields["status"], "reopened": reopened, "stalled": stalled}, nil
}

func anyList(v any) []any {
	l, _ := v.([]any)
	return append([]any(nil), l...)
}
