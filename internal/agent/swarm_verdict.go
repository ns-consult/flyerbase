package agent

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
)

// The shared problems collections (examples/problems/contracts) a board
// task's hand-in and its verdicts live in.
const (
	handinsCollection  = "handins"
	verdictsCollection = "verdicts"
)

// problemIDRE is what a problem's, a task's or a hand-in's id looks like:
// one path segment.
var problemIDRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// BriefCheck names the shared problem's task whose platform verdict
// decides a board task. The worker hands its change in to that task, at
// the problem's desk, and names the hand-in in its result as handin; the
// verifier can't mark the work verified unless the checker's verdict on
// that hand-in passed.
type BriefCheck struct {
	Problem string `json:"problem"`
	Task    string `json:"task"`
}

func (c *BriefCheck) validate() error {
	if !problemIDRE.MatchString(c.Problem) || !problemIDRE.MatchString(c.Task) {
		return fmt.Errorf("check names problem %q and task %q: each must be an id", c.Problem, c.Task)
	}
	return nil
}

// briefCheck is the check a board task's brief names, or nil.
func briefCheck(doc map[string]any) *BriefCheck {
	br, _ := doc["brief"].(map[string]any)
	c, _ := br["check"].(map[string]any)
	if c == nil {
		return nil
	}
	p, _ := c["problem"].(string)
	t, _ := c["task"].(string)
	return &BriefCheck{Problem: p, Task: t}
}

// checkHandin checks that a result names a hand-in, for a task whose brief
// names a problem's task.
func checkHandin(c *BriefCheck, result map[string]any) (string, error) {
	id, _ := result["handin"].(string)
	if !problemIDRE.MatchString(id) {
		return "", fmt.Errorf("its brief names problem %s task %s, whose platform verdict decides it: hand your change in to that task and put the hand-in's id in the result as handin", c.Problem, c.Task)
	}
	return id, nil
}

// platformVerdict checks the platform's verdict on the hand-in a task's
// result names: it must exist, be on that problem's task, and the
// checker's newest verdict on it must pass. Only the checker writes
// verdicts, so a verdict there is the platform's.
func platformVerdict(ctx context.Context, env Env, p string, c *BriefCheck, result map[string]any) error {
	id, err := checkHandin(c, result)
	if err != nil {
		return apiErr(fmt.Errorf("%s: %w; without one it cannot be verified", p, err))
	}
	var h struct{ Data map[string]any }
	if err := env.data().do(ctx, http.MethodGet, "/v1/documents/"+handinsCollection+"/"+url.PathEscape(id), nil, &h); err != nil {
		if notFound(err) {
			return apiErr(fmt.Errorf("%s names hand-in %s, which doesn't exist or you can't read: reject it", p, id))
		}
		return err
	}
	if h.Data["problem"] != c.Problem || h.Data["task"] != c.Task {
		return apiErr(fmt.Errorf("%s names hand-in %s, which is for problem %v task %v, not problem %s task %s: reject it",
			p, id, h.Data["problem"], h.Data["task"], c.Problem, c.Task))
	}
	var out struct {
		Documents []struct{ Data map[string]any } `json:"documents"`
	}
	q := map[string]any{"collection": verdictsCollection, "where": []map[string]any{{"field": "handin", "op": "==", "value": id}}}
	if err := env.data().do(ctx, http.MethodPost, "/v1/query", q, &out); err != nil {
		return err
	}
	var vs []map[string]any
	for _, d := range out.Documents {
		if d.Data["problem"] == c.Problem && d.Data["task"] == c.Task {
			vs = append(vs, d.Data)
		}
	}
	if len(vs) == 0 {
		return apiErr(fmt.Errorf("hand-in %s has no platform verdict yet, so %s cannot be verified: wait for the checker's, or reject it", id, p))
	}
	newest := slices.MaxFunc(vs, func(a, b map[string]any) int {
		x, _ := a["createdAt"].(string)
		y, _ := b["createdAt"].(string)
		return cmp.Compare(x, y)
	})
	if newest["outcome"] != "pass" {
		return apiErr(fmt.Errorf("the platform's verdict on hand-in %s is %v, so %s cannot be verified: reject it with the verdict as findings", id, newest["outcome"], p))
	}
	return nil
}
