package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/modelgw"
)

// Swarm tools, granted by name in a member's spec.tools once the runtime
// runs with -swarm (docs/agents.md#swarms).
const (
	// ToolSwarmPost writes a document to the swarm's board. Members see it
	// through their document triggers on the board collection.
	ToolSwarmPost = "swarm.post"
	// ToolSwarmClaim claims an open task on the board for one of the
	// member's roles, with a conditional write: one claimer wins.
	ToolSwarmClaim = "swarm.claim"
	// ToolSwarmComplete records the result of a task the member claimed.
	ToolSwarmComplete = "swarm.complete"
	// ToolSwarmPlan is the lead's: it splits a goal it claimed into typed
	// task briefs for the swarm's roles (spec.lead).
	ToolSwarmPlan = "swarm.plan"
	// ToolSwarmVerify is the verifier's: it marks finished work verified
	// or rejected, with findings (spec.verify).
	ToolSwarmVerify = "swarm.verify"
	// ToolSwarmRelease hands a claimed task back without a result, with a
	// reason such as test_seems_wrong, so a worker is never pushed to fake one.
	ToolSwarmRelease = "swarm.release"
)

// Board document statuses.
const (
	BoardOpen    = "open"
	BoardClaimed = "claimed"
	BoardDone    = "done"
	// BoardVerified and BoardRejected are the verifier's verdicts on done work.
	BoardVerified = "verified"
	BoardRejected = "rejected"
	// BoardReleased is a task a worker handed back with a reason.
	BoardReleased = "released"
)

var boardID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,100}$`)

// SwarmTools are the board tools for one member of a swarm. now is the
// clock leases are measured by (nil: time.Now).
func SwarmTools(sw *v1alpha1.Swarm, agent string, now func() time.Time) (Custom, error) {
	m, ok := sw.Member(agent)
	if !ok {
		return nil, fmt.Errorf("agent %s is not a member of swarm %s", agent, sw.Metadata.Name)
	}
	if now == nil {
		now = time.Now
	}
	b := board{sw: sw, member: m, mine: sw.RolesOf(agent), now: now}
	tools := Custom{ToolSwarmPost: b.post(), ToolSwarmClaim: b.claim(), ToolSwarmComplete: b.complete(), ToolSwarmRelease: b.release(), ToolSwarmHeartbeat: b.heartbeat()}
	if l := sw.Spec.Lead; l != nil && l.Agent == agent {
		tools[ToolSwarmPlan] = b.plan()
	}
	if v := sw.Spec.Verify; v != nil && v.Agent == agent {
		tools[ToolSwarmVerify] = b.verify()
	}
	return tools, nil
}

type board struct {
	sw     *v1alpha1.Swarm
	member v1alpha1.SwarmMember
	mine   []string // roles the member claims for, the lead role included
	now    func() time.Time
	// strong reads see every write committed before them (boardWake).
	strong bool
}

func (b board) path(id string) (string, error) {
	if !boardID.MatchString(id) {
		return "", fmt.Errorf("board id %q: letters, digits, _ and - only, at most 100", id)
	}
	return b.sw.Spec.Board.Collection + "/" + id, nil
}

func (b board) roles() []string {
	var rs []string
	for _, r := range b.sw.Spec.Roles {
		rs = append(rs, r.Name)
	}
	return rs
}

func (b board) post() Tool {
	return Tool{
		Writes: true,
		Def: modelgw.Tool{Name: toolName(ToolSwarmPost),
			Description: fmt.Sprintf("Post to the %s swarm's shared board. With a role, the post is a task that exactly one member with that role claims (roles: %v). Without one it is a note every member sees.", b.sw.Metadata.Name, b.roles()),
			InputSchema: schema(`{"type":"object","properties":{"id":{"type":"string","description":"Optional board id; letters, digits, _ and -"},"topic":{"type":"string"},"role":{"type":"string"},"data":{"type":"object"}},"required":["topic","data"]}`)},
		Run: func(ctx context.Context, env Env, callID string, in json.RawMessage) (any, error) {
			var a struct {
				ID, Topic, Role string
				Data            map[string]any
			}
			if err := json.Unmarshal(in, &a); err != nil {
				return nil, err
			}
			if a.Role != "" && !slices.Contains(b.roles(), a.Role) {
				return nil, fmt.Errorf("role %q is not one of the swarm's roles %v", a.Role, b.roles())
			}
			if a.ID == "" {
				// Stable across retries of the step, so a retry is not a second post.
				h := sha256.Sum256([]byte(callID))
				a.ID = "p-" + hex.EncodeToString(h[:8])
			}
			p, err := b.path(a.ID)
			if err != nil {
				return nil, err
			}
			doc := map[string]any{"topic": a.Topic, "data": a.Data, "author": b.member.Agent, "postedAt": b.now().UTC().Format(time.RFC3339)}
			if a.Role != "" {
				doc["role"], doc["status"] = a.Role, BoardOpen
			}
			var out map[string]any
			err = env.data().do(ctx, http.MethodPost, "/v1/documents/"+p, doc, &out)
			return out, err
		},
	}
}

// task reads a board document and its version.
func (b board) task(ctx context.Context, env Env, id string) (string, map[string]any, uint64, error) {
	p, err := b.path(id)
	if err != nil {
		return "", nil, 0, err
	}
	var d struct {
		Data    map[string]any
		Version uint64
	}
	q := ""
	if tr := env.Session.Trigger; tr != nil && tr.Subject == "documents/"+p && tr.Sequence != "" {
		// Woken by this document's event: read at least that version.
		q = "?minVersion=" + url.QueryEscape(tr.Sequence)
	}
	if b.strong {
		q = "?consistency=strong"
	}
	if err := env.data().do(ctx, http.MethodGet, "/v1/documents/"+p+q, nil, &d); err != nil {
		return "", nil, 0, err
	}
	return p, d.Data, d.Version, nil
}

// patchIf updates fields on condition that the document is still at
// version. ok is false when another write got there first.
func (b board) patchIf(ctx context.Context, env Env, p string, version uint64, fields map[string]any) (ok bool, err error) {
	var mask []string
	for f := range fields {
		mask = append(mask, f)
	}
	slices.Sort(mask)
	c := env.data()
	c.ifMatch = strconv.FormatUint(version, 10)
	err = c.do(ctx, http.MethodPatch, "/v1/documents/"+p+"?updateMask="+url.QueryEscape(strings.Join(mask, ",")), fields, nil)
	var ae *APIError
	if errors.As(err, &ae) && (ae.Status == http.StatusConflict || ae.Status == http.StatusPreconditionFailed) {
		return false, nil
	}
	return err == nil, err
}

func (b board) claim() Tool {
	return Tool{
		Writes: true,
		Def: modelgw.Tool{Name: toolName(ToolSwarmClaim),
			Description: fmt.Sprintf("Claim an open task on the swarm's board for one of your roles (%v). Exactly one member wins; if claimed is false, another member has it or the tasks it depends on are not finished, so move on.", b.mine),
			InputSchema: schema(`{"type":"object","properties":{"id":{"type":"string"}},"required":["id"]}`)},
		Run: func(ctx context.Context, env Env, _ string, in json.RawMessage) (any, error) {
			var a struct{ ID string }
			if err := json.Unmarshal(in, &a); err != nil {
				return nil, err
			}
			// Read, decide, write on condition of the version read. A
			// conflict means the task changed (or the read was behind the
			// log): read again and decide again.
			for attempt := 1; ; attempt++ {
				res, err := b.tryClaim(ctx, env, a.ID)
				switch {
				case res != nil:
					return res, nil
				case err != nil && (!notFound(err) || attempt == claimAttempts):
					return nil, err
				case attempt == claimAttempts:
					return map[string]any{"claimed": false, "reason": "the task kept changing while claiming it: another member claimed it first"}, nil
				}
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(time.Duration(attempt) * claimBackoff):
				}
			}
		},
	}
}

const (
	claimAttempts = 4
	claimBackoff  = 100 * time.Millisecond
)

// expired reports whether a claim's lease has passed.
func expired(c map[string]any, now time.Time) bool {
	exp, err := time.Parse(time.RFC3339, fmt.Sprint(c["expiresAt"]))
	return err == nil && !now.Before(exp)
}

func notFound(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Status == http.StatusNotFound
}

// tryClaim makes one claim attempt. A non-nil result is final; neither a
// result nor an error means the conditional write lost.
func (b board) tryClaim(ctx context.Context, env Env, id string) (map[string]any, error) {
	p, doc, version, err := b.task(ctx, env, id)
	if err != nil {
		return nil, err
	}
	role, _ := doc["role"].(string)
	if role == "" {
		return nil, fmt.Errorf("%s is a note, not a task", p)
	}
	if !slices.Contains(b.mine, role) {
		return nil, fmt.Errorf("task %s is for role %s; your roles are %v", p, role, b.mine)
	}
	if wait, err := b.waiting(ctx, env, doc); err != nil || wait != "" {
		if err != nil {
			return nil, err
		}
		return map[string]any{"claimed": false, "reason": wait}, nil
	}
	now := b.now().UTC()
	fields := map[string]any{}
	switch doc["status"] {
	case BoardOpen:
	case BoardClaimed:
		c, _ := doc["claim"].(map[string]any)
		lapsed, why := Lapsed(b.sw, doc, now)
		if c != nil && !lapsed && (role != v1alpha1.RoleLead || !expired(c, now)) {
			return map[string]any{"claimed": false, "reason": fmt.Sprintf("claimed by %v until %v", c["agent"], c["expiresAt"])}, nil
		}
		// The claim lapsed: the task is open again, and the attempt is kept.
		if lapsed {
			fields = LapseFields(doc, why, now)
		}
	default:
		return map[string]any{"claimed": false, "reason": fmt.Sprintf("task is %v", doc["status"])}, nil
	}
	exp := b.expiry(role, now, now)
	fields["status"] = BoardClaimed
	claim := map[string]any{"agent": b.member.Agent, "session": env.Session.ID, "claimedAt": now.Format(time.RFC3339), "expiresAt": exp.Format(time.RFC3339)}
	if env.Person != "" {
		claim["onBehalfOf"] = env.Person
	}
	fields["claim"] = claim
	ok, err := b.patchIf(ctx, env, p, version, fields)
	if err != nil || !ok {
		return nil, err
	}
	out := map[string]any{"claimed": true, "id": id, "role": role, "path": p, "expiresAt": exp.Format(time.RFC3339),
		"attempt": len(anyList(doc["attempts"])) + 1}
	brief, _ := doc["brief"].(map[string]any)
	if n := num(brief["maxTokens"]); n > 0 {
		out["maxTokens"] = n
	}
	if n := b.taskCap(brief); n > 0 && role != v1alpha1.RoleLead {
		// Tell the worker its cap up front, so it can release early.
		out["tokenCap"] = n
	}
	return out, nil
}

func (b board) complete() Tool {
	return Tool{
		Writes: true,
		Def: modelgw.Tool{Name: toolName(ToolSwarmComplete),
			Description: "Record the result of a board task you claimed, before your claim expires.",
			InputSchema: schema(`{"type":"object","properties":{"id":{"type":"string"},"result":{"type":"object"}},"required":["id","result"]}`)},
		Run: func(ctx context.Context, env Env, _ string, in json.RawMessage) (any, error) {
			var a struct {
				ID     string
				Result map[string]any
			}
			if err := json.Unmarshal(in, &a); err != nil {
				return nil, err
			}
			// Reads may trail the log: a claim made moments ago can be
			// missing from the first read, so read again before refusing.
			var err error
			for attempt := 1; attempt <= claimAttempts; attempt++ {
				var res map[string]any
				if res, err = b.tryComplete(ctx, env, a.ID, a.Result); res != nil {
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

// tryComplete makes one attempt at completing a task. A nil result with a
// nil error never happens; a non-API error may be a stale read.
func (b board) tryComplete(ctx context.Context, env Env, id string, result map[string]any) (map[string]any, error) {
	p, doc, version, err := b.task(ctx, env, id)
	if err != nil {
		return nil, err
	}
	c, _ := doc["claim"].(map[string]any)
	if doc["status"] != BoardClaimed || c == nil || c["agent"] != b.member.Agent {
		return nil, fmt.Errorf("task %s is not claimed by you", p)
	}
	if lapsed, why := Lapsed(b.sw, doc, b.now().UTC()); lapsed {
		return nil, apiErr(fmt.Errorf("your claim on %s lapsed (%s): claim it again if it is still open", p, why))
	}
	if err := checkOutput(doc, result); err != nil {
		return nil, apiErr(fmt.Errorf("task %s: %w", p, err))
	}
	if c := briefCheck(doc); c != nil {
		if _, err := checkHandin(c, result); err != nil {
			return nil, apiErr(fmt.Errorf("task %s: %w", p, err))
		}
	}
	if doc["role"] == v1alpha1.RoleLead {
		if left, err := b.unfinished(ctx, env, doc); err != nil || left != "" {
			if err == nil {
				err = fmt.Errorf("goal %s cannot be completed yet: %s", p, left)
			}
			return nil, apiErr(err)
		}
	}
	fields := map[string]any{"status": BoardDone, "result": result, "completedAt": b.now().UTC().Format(time.RFC3339)}
	spent(env, id, fields)
	ok, err := b.patchIf(ctx, env, p, version, fields)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("task %s changed while completing it; read it again", p)
	}
	if !b.strict() {
		// Done counts as progress unless each task must be verified.
		b.progress(ctx, env, id, doc, fields, true)
	}
	return map[string]any{"completed": true, "path": p}, nil
}

// spent records what the session's held task spent on the task's patch.
func spent(env Env, id string, fields map[string]any) {
	if t := env.Task; t != nil && t.ID == id {
		fields["tokens"] = t.Tokens
	}
}

// taskCap is the cap the gateway applies to a task with this brief: the
// lower of the swarm's spec.budget.taskTokens and the brief's maxTokens.
func (b board) taskCap(brief map[string]any) int {
	c, n := b.sw.Spec.Budget.TaskTokens, num(brief["maxTokens"])
	if n > 0 && (c == 0 || n < c) {
		c = n
	}
	return c
}
