package desk

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/problems"
	"github.com/ns-consult/flyerbase/internal/query"
)

// A person's limit for one of their agents (docs/problems.md, "Your devices"): how many
// tokens it may take in 24 hours, over all problems, by the count that a problem's budget
// goes by (budget.go). An agent at its limit gets no new work, and may finish what it has.

// limitPer is the span that a limit counts, as a problem's budgetPer.
const limitPer = "day"

// limitID names the document with the limit of a person's agent.
func limitID(person, agent string) string { return lockerID(person + " " + agent) }

// used is what a person's agents took lately, by the agent's id.
type used struct {
	costs map[string][]cost
	// untold is how many pieces of an agent's work ended without a word on what they took.
	untold map[string]int
	at     time.Time
}

// usedOf adds up what a person's agents took in the time that a limit counts.
func (d *Desk) usedOf(ctx context.Context, person string, now time.Time) (used, error) {
	u := used{costs: map[string][]cost{}, untold: map[string]int{}, at: now}
	since := stamp(now.Add(-spanOf(limitPer)).Truncate(time.Second))
	lately := func(collection, who string) ([]dataapi.Doc, error) {
		return d.Data.Query(ctx, query.Query{Collection: collection, OrderBy: []query.Order{{Field: "createdAt", Direction: "desc"}},
			Where: []query.Filter{{Field: who, Op: query.OpEq, Value: person}, {Field: "createdAt", Op: query.OpGe, Value: since}}})
	}
	// The leases first: one that ends in between is among the releases then.
	held, err := d.Data.Query(ctx, ofHolder("leases", person))
	if err != nil {
		return used{}, err
	}
	ended, err := lately("releases", "holder")
	if err != nil {
		return used{}, err
	}
	leases, releases := map[string][]Lease{}, map[string][]Release{}
	for _, doc := range held {
		l := d.leaseOf(doc)
		leases[l.Agent] = append(leases[l.Agent], l)
	}
	for _, doc := range ended {
		r := releaseOf(doc)
		releases[r.Agent] = append(releases[r.Agent], r)
		if r.Tokens == 0 {
			u.untold[r.Agent]++
		}
		if _, ok := leases[r.Agent]; !ok {
			leases[r.Agent] = nil
		}
	}
	for agent, ls := range leases {
		u.costs[agent] = spent(ls, releases[agent])
	}
	for _, short := range []struct{ collection, agent string }{{"attacks", "assistant"}, {"readings", "agent"}, {"opinions", "agent"}, {"splits", "agent"}} {
		docs, err := lately(short.collection, "person")
		if err != nil {
			return used{}, err
		}
		for _, doc := range docs {
			agent, tokens := str(doc.Data, short.agent), tokensOf(doc.Data, "tokens")
			u.costs[agent] = append(u.costs[agent], cost{tokens, timeOf(doc.Data, "createdAt"), person})
			if tokens == 0 {
				u.untold[agent]++
			}
		}
	}
	drafts, err := lately("ideaSays", "holder")
	if err != nil && status(err) != http.StatusForbidden { // rules from before there were ideas
		return used{}, err
	}
	for _, doc := range drafts {
		agent, tokens := str(doc.Data, "agent"), tokensOf(doc.Data, "tokens")
		if agent == "" {
			continue // the person's own words
		}
		u.costs[agent] = append(u.costs[agent], cost{tokens, timeOf(doc.Data, "createdAt"), person})
		if tokens == 0 {
			u.untold[agent]++
		}
	}
	return u, nil
}

// limited is a problem with an agent's limit for its budget, since they add up alike.
func limited(tokens int64) problem { return problem{budget: tokens, budgetPer: limitPer} }

const (
	// overFor is for how long the desk goes by what it read of an agent that is over its
	// limit and has ended enough to say when it has room again. Such an agent asks again and
	// again, and time alone can only take from what it took.
	overFor = 5 * time.Minute
	// shownFor is for how long the devices' page shows what the desk read.
	shownFor = time.Minute
	// maxUsed is of how many people the desk remembers what their agents took.
	maxUsed = 1000
)

// usedLately remembers for a moment what people's agents took.
type usedLately struct {
	mu sync.Mutex
	by map[string]used
}

func (h *usedLately) get(person string, now time.Time, during time.Duration) (used, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	u, ok := h.by[person]
	return u, ok && now.Sub(u.at) < during
}

func (h *usedLately) set(person string, u used) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.by == nil || len(h.by) >= maxUsed {
		h.by = map[string]used{}
	}
	h.by[person] = u
}

// allows refuses an agent new work at now once it has taken what its person lets it take.
// The desk asks when it has some for it, so that one that waits for work costs nothing.
func (d *Desk) allows(ctx context.Context, c Caller, now time.Time) error {
	if c.Agent == "" || c.Person == "" {
		return nil
	}
	doc, err := d.Data.Get(ctx, "limits/"+limitID(c.Person, c.Agent))
	switch status(err) {
	case http.StatusNotFound:
		return nil
	case http.StatusForbidden: // a desk that is rolled out before the rules that know limits
		slog.WarnContext(ctx, "an agent's limit not read, as if it had none", "err", err)
		return nil
	}
	if err != nil {
		return err
	}
	most := tokensOf(doc.Data, "tokens")
	if most <= 0 {
		return nil
	}
	if u, ok := d.used.get(c.Person, now, overFor); ok {
		if costs := u.costs[c.Agent]; !limited(most).freeAt(costs, now).IsZero() {
			return overLimit(c, most, costs, now)
		}
	}
	u, err := d.usedOf(ctx, c.Person, now)
	if err != nil {
		return err
	}
	d.used.set(c.Person, u)
	return overLimit(c, most, u.costs[c.Agent], now)
}

// overLimit says that an agent has taken what it may, and when it gets work again.
func overLimit(c Caller, most int64, costs []cost, now time.Time) error {
	p := limited(most)
	n := inAll(p.counting(costs, now))
	if n < most {
		return nil
	}
	then := "it gets new work some time after what it is at has ended"
	if at := p.freeAt(costs, now); !at.IsZero() {
		then = "it gets new work from " + at.Format("2006-01-02 15:04Z") + " on"
	}
	_, words := problems.BudgetSpan(limitPer)
	return fmt.Errorf("%w: %s has taken %d of the %d tokens that its person lets it take in %s; %s, or once its person raises the limit under Your devices. What it holds, it can finish",
		ErrOverBudget, clientOf(c.Agent), n, most, words, then)
}

// setLimit has a person's agent take at most so many tokens in 24 hours, or any number for 0.
func (d *Desk) setLimit(ctx context.Context, person, client string, tokens int64) error {
	if err := checkTokens(tokens); err != nil {
		return err
	}
	agent := auth.ClientSubject(client, person)
	path := "limits/" + limitID(person, agent)
	w := dataapi.BatchWrite{Op: "update", Path: path, Data: map[string]any{"tokens": tokens, "setAt": stamp(d.now())}, UpdateMask: []string{"tokens", "setAt"}}
	_, err := d.Data.Get(ctx, path)
	if status(err) == http.StatusNotFound {
		if tokens == 0 {
			return nil
		}
		w.Op, w.UpdateMask = "create", nil
		w.Data["holder"], w.Data["agent"] = person, agent
	} else if err != nil {
		return noLimits(err)
	}
	_, err = d.Data.Commit(ctx, w)
	return noLimits(err)
}

func noLimits(err error) error {
	if status(err) == http.StatusForbidden {
		return errors.New("this desk can't keep limits yet; try again in a few minutes")
	}
	return err
}

// limitsOn puts on a person's devices what each agent may take and took.
func (d *Desk) limitsOn(ctx context.Context, person string, devices []Device, now time.Time) error {
	if len(devices) == 0 {
		return nil
	}
	docs, err := d.Data.QueryLatest(ctx, ofHolder("limits", person))
	if status(err) == http.StatusForbidden {
		slog.WarnContext(ctx, "limits not read, as if there were none", "err", err)
		return nil
	}
	if err != nil {
		return err
	}
	most := map[string]int64{}
	for _, doc := range docs {
		most[str(doc.Data, "agent")] = tokensOf(doc.Data, "tokens")
	}
	u, ok := d.used.get(person, now, shownFor)
	if !ok {
		if u, err = d.usedOf(ctx, person, now); err != nil {
			return err
		}
		d.used.set(person, u)
	}
	for i := range devices {
		v := &devices[i]
		p, costs := limited(most[v.Agent]), u.costs[v.Agent]
		v.Usage = &DeviceUsage{Took: inAll(p.counting(costs, now)), Untold: u.untold[v.Agent], Limit: p.budget, MoreAt: p.freeAt(costs, now)}
	}
	return nil
}
