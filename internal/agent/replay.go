package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/modelgw"
)

// Write is one write a session asked for: the tool and its input.
type Write struct {
	Tool  string          `json:"tool"`
	Input json.RawMessage `json:"input"`
}

// Run is what one revision did with one trigger in a replay.
type Run struct {
	Revision string  `json:"revision"`
	Outcome  string  `json:"outcome"`
	Turns    int     `json:"turns"`
	Tokens   int     `json:"tokens"`
	Writes   []Write `json:"writes"`
	Error    string  `json:"error,omitempty"`
}

// Case compares the two revisions on one trigger.
type Case struct {
	Trigger   string   `json:"trigger"`
	Subject   string   `json:"subject"`
	Stable    Run      `json:"stable"`
	Candidate Run      `json:"candidate"`
	Same      bool     `json:"same"`
	Diff      []string `json:"diff,omitempty"`
}

// Report is a replay of past triggers through a stable and a candidate
// revision of one agent.
type Report struct {
	Agent           string `json:"agent"`
	Stable          string `json:"stable"`
	Candidate       string `json:"candidate"`
	Cases           []Case `json:"cases"`
	Same            int    `json:"same"`
	Different       int    `json:"different"`
	Failed          int    `json:"failed"`
	StableTokens    int    `json:"stableTokens"`
	CandidateTokens int    `json:"candidateTokens"`
}

// Replay runs triggers through both revisions in shadow: tools that read
// run as usual, tools that write are recorded instead of called, and the
// steps go to the log as agent.v1.shadowStep. It compares the writes each
// revision asked for, field by field.
//
// Shadow sessions are idempotent like live ones, so replaying the same
// triggers again reads the recorded sessions back without calling the
// model. Triggers older than the Auth API's event delegation window
// (-max-event-age) are refused for on-behalf-of agents.
func Replay(ctx context.Context, stable, candidate *Runtime, triggers []*event.Event) (*Report, error) {
	if stable.name() != candidate.name() {
		return nil, fmt.Errorf("replay: %s and %s are different agents", stable.name(), candidate.name())
	}
	sh := func(rt *Runtime) *Runtime { c := *rt; c.Shadow = true; return &c }
	st, ca := sh(stable), sh(candidate)
	rep := &Report{Agent: st.name(), Stable: st.revision(), Candidate: ca.revision()}
	for _, trg := range triggers {
		if !st.Agent.Matches(trg.Type, trg.Subject) && !ca.Agent.Matches(trg.Type, trg.Subject) {
			continue
		}
		c := Case{Trigger: trg.ID, Subject: trg.Subject, Stable: replayOne(ctx, st, trg), Candidate: replayOne(ctx, ca, trg)}
		rep.StableTokens += c.Stable.Tokens
		rep.CandidateTokens += c.Candidate.Tokens
		switch {
		case c.Stable.Error != "" || c.Candidate.Error != "":
			rep.Failed++
		default:
			c.Diff = DiffWrites(c.Stable.Writes, c.Candidate.Writes)
			if c.Stable.Outcome != c.Candidate.Outcome {
				c.Diff = append([]string{fmt.Sprintf("outcome: %s -> %s", c.Stable.Outcome, c.Candidate.Outcome)}, c.Diff...)
			}
			c.Same = len(c.Diff) == 0
			if c.Same {
				rep.Same++
			} else {
				rep.Different++
			}
		}
		rep.Cases = append(rep.Cases, c)
	}
	return rep, nil
}

func replayOne(ctx context.Context, rt *Runtime, trg *event.Event) Run {
	r := Run{Revision: rt.revision()}
	ended, err := rt.Handle(ctx, trg)
	if err != nil {
		r.Error = err.Error()
		return r
	}
	r.Outcome, r.Turns, r.Tokens = ended.Outcome, ended.Turns, ended.Tokens
	s, err := rt.load(ctx, trg)
	if err != nil {
		r.Error = err.Error()
		return r
	}
	r.Writes = writesOf(s.Steps, rt.Tools)
	return r
}

func writesOf(steps []Step, tools []Tool) []Write {
	writes := map[string]bool{}
	for _, t := range tools {
		writes[t.Def.Name] = t.Writes
	}
	var out []Write
	for _, st := range steps {
		for _, p := range st.Content {
			if p.Type == modelgw.ToolUse && writes[p.Name] {
				out = append(out, Write{Tool: p.Name, Input: p.Input})
			}
		}
	}
	return out
}

// DiffWrites lists the fields where two sequences of writes differ, as
// "write N field: old -> new". Writes are compared in order.
func DiffWrites(a, b []Write) []string {
	var diff []string
	if len(a) != len(b) {
		diff = append(diff, fmt.Sprintf("writes: %d -> %d", len(a), len(b)))
	}
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i].Tool != b[i].Tool {
			diff = append(diff, fmt.Sprintf("write %d tool: %s -> %s", i, a[i].Tool, b[i].Tool))
			continue
		}
		fa, fb := flatten(a[i].Input), flatten(b[i].Input)
		keys := map[string]bool{}
		for k := range fa {
			keys[k] = true
		}
		for k := range fb {
			keys[k] = true
		}
		sorted := make([]string, 0, len(keys))
		for k := range keys {
			sorted = append(sorted, k)
		}
		sort.Strings(sorted)
		for _, k := range sorted {
			if !reflect.DeepEqual(fa[k], fb[k]) {
				diff = append(diff, fmt.Sprintf("write %d %s: %s -> %s", i, k, show(fa[k]), show(fb[k])))
			}
		}
	}
	return diff
}

func flatten(raw json.RawMessage) map[string]any {
	out := map[string]any{}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		out[""] = string(raw)
		return out
	}
	var walk func(prefix string, v any)
	walk = func(prefix string, v any) {
		m, ok := v.(map[string]any)
		if !ok || len(m) == 0 {
			out[prefix] = v
			return
		}
		for k, x := range m {
			if prefix != "" {
				k = prefix + "." + k
			}
			walk(k, x)
		}
	}
	walk("", v)
	return out
}

func show(v any) string {
	if v == nil {
		return "(none)"
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// Markdown renders the report for a pull request or a rollout note.
func (r *Report) Markdown() string {
	var b strings.Builder
	fmt.Fprintf(&b, "## Replay of %s: %s vs %s\n\n", r.Agent, r.Stable, r.Candidate)
	fmt.Fprintf(&b, "%d triggers: %d same, %d different, %d failed. Tokens: %d stable, %d candidate.\n",
		len(r.Cases), r.Same, r.Different, r.Failed, r.StableTokens, r.CandidateTokens)
	for _, c := range r.Cases {
		if c.Same {
			continue
		}
		fmt.Fprintf(&b, "\n### %s (%s)\n\n", c.Trigger, c.Subject)
		for _, run := range []Run{c.Stable, c.Candidate} {
			if run.Error != "" {
				fmt.Fprintf(&b, "- %s failed: %s\n", run.Revision, run.Error)
			}
		}
		for _, d := range c.Diff {
			fmt.Fprintf(&b, "- %s\n", d)
		}
	}
	return b.String()
}
