package desk

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// cost is what a piece of work took, by its agent's own count, and when that ended: the
// zero time while it goes on. holder is who did it, as Caller.holder has it.
type cost struct {
	tokens int64
	ended  time.Time
	holder string
}

// inAll is what these took together.
func inAll(costs []cost) int64 {
	var n int64
	for _, c := range costs {
		n += c.tokens
	}
	return n
}

// spent is what tries at a problem's changes and tests took, by their
// holders' own counts: each release's tokens, and the tokens of each lease,
// lapsed or not, that hasn't ended in one of the releases. The projection can
// show a release before it drops the lease the same write deleted, so a lease
// counts only until its release shows.
func spent(leases []Lease, releases []Release) []cost {
	out := make([]cost, 0, len(leases)+len(releases))
	ended := map[string]bool{}
	for _, r := range releases {
		out = append(out, cost{r.Tokens, r.At, r.Holder})
		ended[r.id] = true
	}
	for _, l := range leases {
		if !ended[l.attemptID()] {
			out = append(out, cost{tokens: l.Tokens, holder: l.Holder})
		}
	}
	return out
}

// attacking is what attacks on tests took, by the assistants' own counts.
func attacking(attacks []dataapi.Doc) []cost {
	out := make([]cost, 0, len(attacks))
	for _, a := range attacks {
		by := Caller{Person: str(a.Data, "person"), Agent: str(a.Data, "assistant")}
		out = append(out, cost{tokensOf(a.Data, "tokens"), timeOf(a.Data, "createdAt"), by.holder()})
	}
	return out
}

// reading is what reading the changes of a task took, and judging the
// objections to them, by the agents' own counts, or those of all of the problem's
// tasks if it names none.
func reading(readings map[string][]Reading, task string) []cost {
	var out []cost
	for _, rs := range readings {
		for _, r := range rs {
			if task != "" && r.Task != task {
				continue
			}
			out = append(out, cost{r.Tokens, r.At, r.Holder})
			if r.Test != nil && r.Test.Opinion != nil {
				out = append(out, cost{r.Test.Opinion.Tokens, r.Test.Opinion.At, r.Test.Opinion.Holder})
			}
		}
	}
	return out
}

// deciding is what it took agents to judge an item's parts, or those of all items if
// task is "", by their own counts, and how many of them didn't say.
func deciding(decided map[string]*Decision, task string) (costs []cost, untold int) {
	for _, is := range decided {
		if is.Agent == "" || task != "" && is.task != task {
			continue
		}
		if costs = append(costs, cost{is.Tokens, is.At, is.Holder}); is.Tokens == 0 {
			untold++
		}
	}
	return costs, untold
}

// tokensOn is what these tasks took so far, by the agents' own counts, and costsOn each
// piece of work on them.
func tokensOn(tasks []TaskStatus) int64 { return inAll(costsOn(tasks)) }

func costsOn(tasks []TaskStatus) []cost {
	var out []cost
	for _, ts := range tasks {
		out = append(out, ts.costs...)
	}
	return out
}

// spanOf is how far back a budget counts that renews each day, week or month, and 0 for
// anything else.
func spanOf(per string) time.Duration {
	span, _ := problems.BudgetSpan(per)
	return span
}

// counting is what of these costs counts against the problem's budget at now: all of it,
// or what goes on and what ended lately if the budget renews. Where only the owner's side
// counts, what members and their agents took doesn't.
func (p problem) counting(costs []cost, now time.Time) []cost {
	span := spanOf(p.budgetPer)
	var out []cost
	for _, c := range costs {
		if p.ownerCounts && c.holder != p.owner && !strings.HasPrefix(c.holder, "agent:") {
			continue
		}
		if span == 0 || c.ended.IsZero() || now.Sub(c.ended) < span {
			out = append(out, c)
		}
	}
	return out
}

// freeAt is when a problem's budget that is spent and renews has room again, to the next
// minute, if nobody takes any more meanwhile: when enough of what counts at now is too
// long ago. It is the zero time if there is room, if the budget doesn't renew, and while
// what goes on has taken all of it.
func (p problem) freeAt(costs []cost, now time.Time) time.Time {
	span := spanOf(p.budgetPer)
	counts := p.counting(costs, now)
	n := inAll(counts)
	if span == 0 || p.budget <= 0 || n < p.budget {
		return time.Time{}
	}
	slices.SortFunc(counts, func(a, b cost) int { return a.ended.Compare(b.ended) })
	for _, c := range counts {
		if c.ended.IsZero() {
			continue
		}
		if n -= c.tokens; n < p.budget {
			return c.ended.UTC().Add(span + time.Minute - time.Nanosecond).Truncate(time.Minute)
		}
	}
	return time.Time{}
}

// within refuses new work once these costs are all that the problem's budget has at now.
func (p problem) within(costs []cost, now time.Time) error {
	n := inAll(p.counting(costs, now))
	if p.budget <= 0 || n < p.budget {
		return nil
	}
	in, then := "", "its owner can raise its budget"
	if _, words := problems.BudgetSpan(p.budgetPer); words != "" {
		in = " in the last " + words
	}
	if at := p.freeAt(costs, now); !at.IsZero() {
		then = "there is more from " + at.Format("2006-01-02 15:04Z") + " on"
	}
	return fmt.Errorf("%w: problem %s has spent %d of its %d tokens%s; %s", ErrOverBudget, p.id, n, p.budget, in, then)
}

// affords refuses new work at now once the problem has spent its budget: with those
// who have or had its tasks, with those who attacked its tests, with those who read
// its changes, and with those who judged what others found or named.
func (d *Desk) affords(ctx context.Context, p problem, held map[string]Lease, releases []Release, now time.Time) error {
	if p.budget <= 0 {
		return nil
	}
	attacks, err := d.byProblem(ctx, "attacks", p.id)
	if err != nil {
		return err
	}
	readings, err := d.readings(ctx, &board{}, p.id) // only what they took counts here
	if err != nil {
		return err
	}
	var judging []cost
	if slices.ContainsFunc(releases, func(r Release) bool { return len(r.Parts) > 0 }) {
		decided, err := d.decisions(ctx, p.id)
		if err != nil {
			return err
		}
		judging, _ = deciding(decided, "")
	}
	return p.within(slices.Concat(spent(slices.Collect(maps.Values(held)), releases), attacking(attacks), reading(readings, ""), judging), now)
}
