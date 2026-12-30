package rules

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/event"
)

// Flip is one request the two rulesets decide differently.
type Flip struct {
	Request   Request  `json:"request"`
	Live      bool     `json:"live"`
	Candidate bool     `json:"candidate"`
	LiveBy    []string `json:"liveReasons,omitempty"`
	CandBy    []string `json:"candidateReasons,omitempty"`
	CandErr   string   `json:"candidateError,omitempty"`
}

// Report compares a candidate ruleset with the live one over a set of
// recorded requests: the semantic diff the spec asks to post on a pull
// request, and the evidence for promoting a ruleset.
type Report struct {
	Live      string         `json:"liveRevision"`
	Candidate string         `json:"candidateRevision"`
	Total     int            `json:"total"`
	Skipped   int            `json:"skipped"`
	Granted   int            `json:"newlyAllowed"`
	Revoked   int            `json:"newlyDenied"`
	ByAction  map[string]int `json:"flipsByAction,omitempty"`
	ByPolicy  map[string]int `json:"flipsByPolicy,omitempty"`
	Flips     []Flip         `json:"flips,omitempty"`
}

// Diff evaluates every request against live and candidate with the same
// loader and clock, and reports where they disagree. Requests live cannot
// evaluate (bad input) are skipped; ones only the candidate rejects count
// as newly denied.
func Diff(ctx context.Context, live, cand *RuleSet, loader Loader, now time.Time, reqs []Request) (Report, error) {
	e := New(live)
	e.Loader = loader
	rep := Report{Live: live.Revision, Candidate: cand.Revision, ByAction: map[string]int{}, ByPolicy: map[string]int{}}
	for _, r := range reqs {
		if err := ctx.Err(); err != nil {
			return rep, err
		}
		rep.Total++
		a, err := e.evaluate(ctx, live, r, now)
		if err != nil {
			if IsBadInput(err) {
				rep.Skipped++
				continue
			}
			return rep, err
		}
		b, err := e.evaluate(ctx, cand, r, now)
		f := Flip{Request: r, Live: a.Allow, LiveBy: a.Reasons}
		if err != nil {
			if !IsBadInput(err) {
				return rep, err
			}
			f.CandErr = err.Error()
		} else {
			f.Candidate, f.CandBy = b.Allow, b.Reasons
		}
		if f.Live == f.Candidate {
			continue
		}
		if f.Candidate {
			rep.Granted++
		} else {
			rep.Revoked++
		}
		rep.ByAction[r.Action]++
		for _, p := range symmetric(f.LiveBy, f.CandBy) {
			rep.ByPolicy[p]++
		}
		rep.Flips = append(rep.Flips, f)
	}
	return rep, nil
}

// symmetric returns the policies that decided on one side only: the ones
// whose change caused the flip.
func symmetric(a, b []string) []string {
	var out []string
	for _, x := range a {
		if !slices.Contains(b, x) {
			out = append(out, x)
		}
	}
	for _, x := range b {
		if !slices.Contains(a, x) {
			out = append(out, x)
		}
	}
	if len(out) == 0 {
		out = []string{"(default deny)"}
	}
	return out
}

// ReadRequests reads JSON lines. Each line is either a Request or a
// decision log CloudEvent (decision.v1.made), whose data has the same
// subject, action, resource and context fields.
func ReadRequests(r io.Reader) ([]Request, error) {
	var out []Request
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 4<<20)
	n := 0
	for sc.Scan() {
		n++
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		var probe struct {
			SpecVersion string          `json:"specversion"`
			Type        string          `json:"type"`
			Data        json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal([]byte(line), &probe); err != nil {
			return nil, fmt.Errorf("line %d: %w", n, err)
		}
		raw := []byte(line)
		if probe.SpecVersion != "" {
			if probe.Type != DecisionMade {
				continue
			}
			raw = probe.Data
		}
		var req Request
		if err := event.Unmarshal(raw, &req); err != nil {
			return nil, fmt.Errorf("line %d: %w", n, err)
		}
		out = append(out, req.restoreDoubles())
	}
	return out, sc.Err()
}

// Markdown renders the report for a pull request comment.
func (r Report) Markdown(maxFlips int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "### Ruleset diff: `%s` → `%s`\n\n", r.Live, r.Candidate)
	flips := len(r.Flips)
	if flips == 0 {
		fmt.Fprintf(&b, "No decision changes across %d recorded requests (%d skipped).\n", r.Total, r.Skipped)
		return b.String()
	}
	fmt.Fprintf(&b, "**%d of %d** recorded requests change: %d newly allowed, %d newly denied (%d skipped).\n\n",
		flips, r.Total, r.Granted, r.Revoked, r.Skipped)
	b.WriteString("| Action | Flips |\n|---|---|\n")
	for _, k := range sortedKeys(r.ByAction) {
		fmt.Fprintf(&b, "| `%s` | %d |\n", k, r.ByAction[k])
	}
	b.WriteString("\n| Policy | Flips |\n|---|---|\n")
	for _, k := range sortedKeys(r.ByPolicy) {
		fmt.Fprintf(&b, "| `%s` | %d |\n", k, r.ByPolicy[k])
	}
	b.WriteString("\n| Subject | Action | Resource | Live | Candidate |\n|---|---|---|---|---|\n")
	verdict := map[bool]string{true: "allow", false: "deny"}
	for i, f := range r.Flips {
		if i == maxFlips {
			fmt.Fprintf(&b, "\n…and %d more.\n", flips-maxFlips)
			break
		}
		c := verdict[f.Candidate]
		if f.CandErr != "" {
			c = "error"
		}
		fmt.Fprintf(&b, "| `%s::%s` | `%s` | `%s::%s` | %s | %s |\n", f.Request.Subject.Type, f.Request.Subject.ID,
			f.Request.Action, f.Request.Resource.Type, f.Request.Resource.ID, verdict[f.Live], c)
	}
	return b.String()
}

func sortedKeys(m map[string]int) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	slices.SortFunc(ks, func(a, b string) int {
		if m[a] != m[b] {
			return m[b] - m[a]
		}
		return strings.Compare(a, b)
	})
	return ks
}
