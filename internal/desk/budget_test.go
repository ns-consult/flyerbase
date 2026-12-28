package desk

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/dataapi"
)

// A problem's budget caps what its attempts spend. The feed says when it
// runs low and when it is spent; then the desk gives out no new work,
// though a lease already held runs on, until the owner raises it. A lapsed
// lease's tokens count before the sweep records them, and after.
func TestBudget(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	owner := func(ok func(Status) bool) Status { return w.feed(&olivia, Caller{Person: "olivia"}, "p1", ok) }
	spentIs := func(n int64) func(Status) bool { return func(st Status) bool { return st.Tokens == n } }
	heartbeat := func(c Caller, task string, tokens int64) {
		t.Helper()
		if _, err := w.desk.Heartbeat(ctx, c, task, "", tokens); err != nil {
			t.Fatal(err)
		}
	}
	house := Caller{Agent: "house"}
	overBudget := func(want string) {
		t.Helper()
		_, err := w.desk.Next(ctx, house, "p1")
		if !errors.Is(err, ErrOverBudget) || err.Error() != want {
			t.Fatalf("next once the budget is spent: %v", err)
		}
	}

	if st := owner(nil); st.Budget != 0 || st.Attention != nil {
		t.Fatalf("no budget: %+v", st)
	}
	w.write(olivia, update("problems/p1", map[string]any{"budget": 1000}))
	if st := owner(func(st Status) bool { return st.Budget == 1000 }); st.Tokens != 0 || st.Attention != nil {
		t.Fatalf("a new budget: %+v", st)
	}

	// Alice's agent spends 700 of it, which needs nobody yet.
	cc := Caller{Person: "alice", Agent: "cc"}
	la := w.next(cc)
	heartbeat(cc, la.Task, 700)
	if st := owner(spentIs(700)); st.Attention != nil {
		t.Fatalf("at 70%%: %+v", st.Attention)
	}

	// Bob spends 100 more: 80%, so it runs low. Only the problem needs a
	// person, not a task.
	w.advance(time.Second)
	lb := w.next(bob)
	heartbeat(bob, lb.Task, 100)
	st := owner(spentIs(800))
	low := []Attention{{Reason: NeedsBudgetLow, Detail: "The problem has spent 80% of its budget: 800 tokens of 1,000.",
		Fix: "Raise the problem's budget if the tasks left need more: once it is spent, the desk gives out no new work."}}
	if !reflect.DeepEqual(st.Attention, low) || st.NeedYou != 0 {
		t.Fatalf("at 80%%: %+v, %d tasks need a person", st.Attention, st.NeedYou)
	}

	// Alice's agent gives its task back, and Bob's heartbeat takes the
	// rest. The desk hands out nothing more, to anyone.
	if _, err := w.desk.Release(ctx, cc, la.Task, WhyTooBig, "", 700); err != nil {
		t.Fatal(err)
	}
	heartbeat(bob, lb.Task, 300)
	st = owner(func(st Status) bool { return st.Tokens == 1000 && len(taskIn(t, st, la.Task).Attempts) == 1 })
	spentAll := []Attention{{Reason: NeedsBudgetSpent,
		Detail: "The problem has spent its budget: 1,000 tokens of 1,000. The desk gives out no new work; leases already held run on.",
		Fix:    "Raise the problem's budget to hand out tasks again."}}
	if !reflect.DeepEqual(st.Attention, spentAll) {
		t.Fatalf("spent: %+v", st.Attention)
	}
	w.waitFor(w.desk.Data, "releases", "problem", "p1", 1)
	overBudget("over budget: problem p1 has spent 1000 of its 1000 tokens; its owner can raise its budget")
	if _, err := w.desk.Next(ctx, cc, "p1"); !errors.Is(err, ErrOverBudget) {
		t.Fatalf("next for alice's agent: %v", err)
	}

	// Bob's lease runs on: he gets it back, and his heartbeats count.
	if l, err := w.desk.Next(ctx, bob, "p1"); err != nil || l.Task != lb.Task {
		t.Fatalf("bob's lease: %+v, %v", l, err)
	}
	heartbeat(bob, lb.Task, 450)
	owner(spentIs(1150))

	// It lapses. Until the sweep records its release, its tokens count;
	// once it has, the release's do, and only once.
	w.advance(DefaultLease + time.Second)
	if st := owner(nil); st.Tokens != 1150 || taskIn(t, st, lb.Task).Holder != nil || st.Attention[0].Reason != NeedsBudgetSpent {
		t.Fatalf("a lapsed lease: %d tokens, %+v", st.Tokens, st.Attention)
	}
	overBudget("over budget: problem p1 has spent 1150 of its 1000 tokens; its owner can raise its budget")
	if n, err := w.desk.Sweep(ctx, "p1"); err != nil || n != 1 {
		t.Fatalf("sweep: %d, %v", n, err)
	}
	w.waitFor(w.desk.Data, "releases", "problem", "p1", 2)
	overBudget("over budget: problem p1 has spent 1150 of its 1000 tokens; its owner can raise its budget")

	// The owner raises it, and the desk hands out tasks again.
	w.write(olivia, update("problems/p1", map[string]any{"budget": 5000}))
	if st := owner(func(st Status) bool { return st.Budget == 5000 }); st.Tokens != 1150 || st.Attention != nil {
		t.Fatalf("raised: %+v", st)
	}
	w.advance(time.Second)
	if l := w.next(house); l.Task == "" {
		t.Fatal("no task once the budget is raised")
	}
}

// What a problem's budget needs: nothing below LowBudget percent, a look
// at it or once the forecast's low end needs more than is left, and a raise
// once it is spent. A forecast's range goes in the detail, and the fix says
// what budget covers its high end when the budget doesn't.
func TestBudgetAttention(t *testing.T) {
	look := "Raise the problem's budget if the tasks left need more: once it is spent, the desk gives out no new work."
	raise := "Raise the problem's budget to hand out tasks again."
	left := Forecast{Left: 2, Done: 1, Need: 2}
	ranged := Forecast{Left: 2, Done: 3, TokensLow: 3000, TokensHigh: 5000}
	one := Forecast{Left: 1, Done: 3, TokensLow: 500, TokensHigh: 1500}
	for _, c := range []struct {
		name          string
		spent, budget int64
		f             Forecast
		want          []Attention
	}{
		{"no budget", 5000, 0, left, nil},
		{"nothing left to do", 5000, 1000, Forecast{Done: 3}, nil},
		{"under 80%", 7999, 10000, left, nil},
		{"80%", 8000, 10000, left, []Attention{{Reason: NeedsBudgetLow, Detail: "The problem has spent 80% of its budget: 8,000 tokens of 10,000.", Fix: look}}},
		{"99%", 9999, 10000, left, []Attention{{Reason: NeedsBudgetLow, Detail: "The problem has spent 99% of its budget: 9,999 tokens of 10,000.", Fix: look}}},
		{"80% with a forecast that fits", 8000, 10000, one, []Attention{{Reason: NeedsBudgetLow,
			Detail: "The problem has spent 80% of its budget: 8,000 tokens of 10,000. The forecast says the task left takes 500 to 1,500 more.", Fix: look}}},
		{"80% with a forecast that just fits", 8500, 10000, one, []Attention{{Reason: NeedsBudgetLow,
			Detail: "The problem has spent 85% of its budget: 8,500 tokens of 10,000. The forecast says the task left takes 500 to 1,500 more.", Fix: look}}},
		{"a forecast that fits", 1000, 10000, ranged, nil},
		{"only its high end doesn't fit", 6000, 10000, ranged, nil},
		{"its low end just fits", 7000, 10000, ranged, nil},
		{"its low end doesn't fit", 7001, 10000, ranged, []Attention{{Reason: NeedsBudgetLow,
			Detail: "The problem has spent 70% of its budget: 7,001 tokens of 10,000. The forecast says the 2 tasks left take 3,000 to 5,000 more.",
			Fix:    look + " A budget of 12,001 tokens covers the forecast's high end."}}},
		{"spent", 10000, 10000, left, []Attention{{Reason: NeedsBudgetSpent,
			Detail: "The problem has spent its budget: 10,000 tokens of 10,000. The desk gives out no new work; leases already held run on.", Fix: raise}}},
		{"over, with a forecast", 1234567, 1000000, ranged, []Attention{{Reason: NeedsBudgetSpent,
			Detail: "The problem has spent its budget: 1,234,567 tokens of 1,000,000. The desk gives out no new work; leases already held run on. " +
				"The forecast says the 2 tasks left take 3,000 to 5,000 more.",
			Fix: raise + " A budget of 1,239,567 tokens covers the forecast's high end."}}},
	} {
		if got := budgetAttention(c.spent, c.budget, c.f); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s:\n got %+v\nwant %+v", c.name, got, c.want)
		}
	}
}

// A problem has spent its releases' tokens and its leases', lapsed or
// not, and a lease whose release already shows counts once.
func TestSpent(t *testing.T) {
	at := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	l1 := Lease{Task: "t1", ClaimedAt: at, Tokens: 40}
	l2 := Lease{Task: "t2", ClaimedAt: at.Add(time.Second), Tokens: 7}
	older := Release{Task: "t1", Tokens: 100, id: "t1-1"}
	ended := Release{Task: "t1", Tokens: 50, id: l1.attemptID()}
	for _, c := range []struct {
		name     string
		leases   []Lease
		releases []Release
		want     int64
	}{
		{"nothing", nil, nil, 0},
		{"leases", []Lease{l1, l2}, nil, 47},
		{"releases", nil, []Release{older, ended}, 150},
		{"a lease whose release shows", []Lease{l1, l2}, []Release{older, ended}, 157},
		{"another lease on the task", []Lease{l1, l2}, []Release{older}, 147},
	} {
		if got := inAll(spent(c.leases, c.releases)); got != c.want {
			t.Errorf("%s: %d, want %d", c.name, got, c.want)
		}
	}
	if id := l2.attemptID(); id != "t2-1798027201000000000" {
		t.Errorf("attempt id %s", id)
	}
}

// What attacking tests takes counts against the budget as the rest does. Once that is
// spent, there is nothing more to attack either.
func TestAttacksCostTokens(t *testing.T) {
	w := autoWorld(t)
	ctx := context.Background()
	w.draft("a1", "one")
	w.draft("a2", "two")
	w.write(olivia, update("problems/auto", map[string]any{"budget": 1000}))
	attack := func(spec string, tokens int64) error {
		t.Helper()
		rec, err := w.desk.Attack(ctx, as(w.url, bobsClaude), codex, "auto", spec, attackWith("a", "b", "c"), tokens)
		if err != nil {
			return err
		}
		data := w.written("attacks/" + rec.ID).Data
		checkSchema(t, "attacks", data)
		if rec.Tokens != tokens || attackOf(dataapi.Doc{Data: data}).Tokens != tokens {
			t.Errorf("an attack that took %d is recorded as %+v, %v", tokens, rec, data)
		}
		return nil
	}
	for _, bad := range []int64{-1, MaxAttemptTokens + 1} {
		if err := attack("one", bad); err == nil || err.Error() != checkTokens(bad).Error() {
			t.Errorf("an attack that took %d: %v", bad, err)
		}
	}
	if err := attack("one", 999); err != nil {
		t.Fatal(err)
	}
	st := w.feed(&asOlivia, Caller{Person: "olivia"}, "auto", nil)
	if a1, a2 := taskIn(t, st, "a1"), taskIn(t, st, "a2"); st.Tokens != 999 || a1.Tokens != 999 || a2.Tokens != 0 || st.Untold != 0 {
		t.Fatalf("it has spent %d, %d of it on a1 and %d on a2, and %d didn't say", st.Tokens, a1.Tokens, a2.Tokens, st.Untold)
	}
	if r, err := w.desk.ReviewNext(ctx, as(w.url, bobsClaude), codex, "auto"); err != nil || r.Spec != "two" {
		t.Fatalf("with one token left, to attack: %s, %v", r.Spec, err)
	}
	w.renews("auto", func() error { _, err := w.desk.ReviewNext(ctx, as(w.url, bobsClaude), codex, "auto"); return err })

	if err := attack("two", 1); err != nil {
		t.Fatal(err)
	}
	const spent = "over budget: problem auto has spent 1000 of its 1000 tokens; its owner can raise its budget"
	if _, err := w.desk.ReviewNext(ctx, as(w.url, asOlivia), oliviasGemini.assistant(), "auto"); !errors.Is(err, ErrOverBudget) || err.Error() != spent {
		t.Errorf("tests to attack: %v", err)
	}
	if _, err := w.desk.Next(ctx, bob, "auto"); !errors.Is(err, ErrOverBudget) || err.Error() != spent {
		t.Errorf("a change to make: %v", err)
	}
	if _, err := w.desk.WriteNext(ctx, bobsHelper.caller(), "auto", ""); !errors.Is(err, ErrOverBudget) || err.Error() != spent {
		t.Errorf("tests to write: %v", err)
	}
}

// An agent's work that ended without a count isn't work that took nothing: the feed
// says how much of it there is. What people do themselves takes no tokens.
func TestUntold(t *testing.T) {
	attack := func(tokens any) dataapi.Doc { return dataapi.Doc{Data: map[string]any{"tokens": tokens}} }
	judged := func(tokens int64) *Brought { return &Brought{Opinion: &Opinion{Tokens: tokens}} }
	for _, c := range []struct {
		name     string
		releases []Release
		attacks  []dataapi.Doc
		readings map[string][]Reading
		want     int
	}{
		{name: "nothing"},
		{name: "tries", releases: []Release{{Agent: "cc"}, {Agent: "cc", Tokens: 5}, {Agent: "cc", For: ForTests, Reason: ReasonExpired}}, want: 2},
		{name: "a person's own", releases: []Release{{Holder: "bob"}}},
		{name: "attacks", attacks: []dataapi.Doc{attack(nil), attack(5.0), attack(0.0)}, want: 2},
		{name: "readings", readings: map[string][]Reading{"t1-1": {{Task: "t1"}, {Task: "t1", Tokens: 5}}, "t2-1": {{Task: "t2"}}}, want: 1},
		{name: "judgments", readings: map[string][]Reading{"t1-1": {{Task: "t1", Tokens: 5, Test: judged(0)}, {Task: "t1", Tokens: 5, Test: judged(5)}, {Task: "t1", Tokens: 5, Test: &Brought{}}}}, want: 1},
		{name: "all of it", releases: []Release{{Agent: "cc"}}, attacks: []dataapi.Doc{attack(nil)}, readings: map[string][]Reading{"t1-1": {{Task: "t1", Test: judged(0)}}}, want: 4},
	} {
		if got := untold(c.releases, c.attacks, c.readings, "t1"); got != c.want {
			t.Errorf("%s: %d, want %d", c.name, got, c.want)
		}
	}
}

func TestGrouped(t *testing.T) {
	for n, want := range map[int64]string{0: "0", 999: "999", 1000: "1,000", 123456: "123,456", 1234567: "1,234,567"} {
		if got := grouped(n); got != want {
			t.Errorf("grouped(%d) = %s, want %s", n, got, want)
		}
	}
}

// A budget that renews is for what goes on, and for what ended less than a day, a week
// or a month ago. Once that is all it has, there is more when enough of it is older.
func TestBudgetCounts(t *testing.T) {
	const hour, day = time.Hour, 24 * time.Hour
	now := time.Date(2026, 12, 25, 20, 0, 30, 0, time.UTC)
	ago := func(tokens int64, d time.Duration) cost { return cost{tokens: tokens, ended: now.Add(-d)} }
	goesOn := func(tokens int64) cost { return cost{tokens: tokens} }
	in := now.Add
	for _, c := range []struct {
		name, per string
		costs     []cost
		spent     int64
		free      time.Time
	}{
		{"nothing", "week", nil, 0, time.Time{}},
		{"without that, all there ever was", "", []cost{ago(600, 1000*day), ago(400, hour)}, 1000, time.Time{}},
		{"just less than a day ago", "day", []cost{ago(1000, day-time.Nanosecond)}, 1000, in(30 * time.Second)},
		{"a day ago", "day", []cost{ago(1000, day)}, 0, time.Time{}},
		{"just less than a week ago", "week", []cost{ago(1000, 7*day-time.Nanosecond)}, 1000, in(30 * time.Second)},
		{"a week ago", "week", []cost{ago(1000, 7*day)}, 0, time.Time{}},
		{"just less than a month ago", "month", []cost{ago(1000, 30*day-time.Nanosecond)}, 1000, in(30 * time.Second)},
		{"a month ago", "month", []cost{ago(1000, 30*day)}, 0, time.Time{}},
		{"one token is left", "week", []cost{ago(999, hour), ago(1000, 8*day)}, 999, time.Time{}},
		{"a whole minute stays as it is", "day", []cost{ago(1000, 30*time.Second)}, 1000, in(day - 30*time.Second)},
		{"any other is the next one", "day", []cost{ago(1000, 31*time.Second)}, 1000, in(day - 30*time.Second)},
		{"the oldest goes first", "week", []cost{ago(300, hour), ago(400, 6*day), ago(400, 3*day)}, 1100, in(day + 30*time.Second)},
		{"it isn't enough that one goes", "week", []cost{ago(900, hour), ago(50, 6*day), ago(51, 5*day)}, 1001, in(day + 30*time.Second)},
		{"it takes two", "week", []cost{ago(900, hour), ago(50, 6*day), ago(150, 5*day)}, 1100, in(2*day + 30*time.Second)},
		{"it goes on", "week", []cost{goesOn(1000), ago(500, hour)}, 1500, time.Time{}},
		{"it goes on beside the rest", "week", []cost{ago(500, hour), goesOn(999)}, 1499, in(7*day - hour + 30*time.Second)},
	} {
		p := problem{id: "p", budget: 1000, budgetPer: c.per}
		costs := slices.Clone(c.costs)
		if got := inAll(p.counting(c.costs, now)); got != c.spent {
			t.Errorf("%s: %d count, want %d", c.name, got, c.spent)
		}
		if got := p.freeAt(c.costs, now); got != c.free {
			t.Errorf("%s: there is more at %s, want %s", c.name, got, c.free)
		}
		if !slices.Equal(c.costs, costs) {
			t.Errorf("%s: the costs are in another order now: %v", c.name, c.costs)
		}
		if err := p.within(c.costs, now); (err != nil) != (c.spent >= 1000) {
			t.Errorf("%s: %v", c.name, err)
		}
		if err := (problem{id: "p", budgetPer: c.per}).within(c.costs, now); err != nil {
			t.Errorf("%s, without a budget: %v", c.name, err)
		}
	}
	for per, want := range map[string]string{"day": "day", "week": "week", "month": "month", "year": "", "": ""} {
		if p := problemOf("p", map[string]any{"budget": 5.0, "budgetPer": per}); p.budget != 5 || p.budgetPer != want {
			t.Errorf("a budget for each %q is %d for each %q", per, p.budget, p.budgetPer)
		}
	}
	if p := problemOf("p", map[string]any{"budgetPer": "week"}); p.budgetPer != "" {
		t.Errorf("no budget, and it renews each %s", p.budgetPer)
	}
}

// With a budget for each week the desk gives out work again by itself, once enough of
// what was spent is older than that. So nobody is asked to raise it, and the feed says
// what counts and from when on there is more.
func TestBudgetRenews(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	const day = 24 * time.Hour
	cc, house := Caller{Person: "alice", Agent: "cc"}, Caller{Agent: "house"}
	works := func(c Caller, tokens int64) {
		t.Helper()
		if _, err := w.desk.Release(ctx, c, w.next(c).Task, WhyOutOfTime, "", tokens); err != nil {
			t.Fatal(err)
		}
		w.advance(time.Second)
	}
	says := func(tokens, spent int64, free time.Time) {
		t.Helper()
		st := w.feed(&olivia, Caller{Person: "olivia"}, "p1", func(st Status) bool { return st.Tokens == tokens })
		if st.Budget != 1000 || st.BudgetPer != "week" || st.BudgetSpent != spent || !st.BudgetFreeAt.Equal(free) || st.Attention != nil {
			t.Fatalf("it says %d of %d each %q, more at %s, %+v; want %d, %s", st.BudgetSpent, st.Budget, st.BudgetPer, st.BudgetFreeAt, st.Attention, spent, free)
		}
	}
	overBudget := func(want string) {
		t.Helper()
		if _, err := w.desk.Next(ctx, house, "p1"); !errors.Is(err, ErrOverBudget) || err.Error() != "over budget: problem p1 has spent "+want {
			t.Fatalf("next for a house agent: %v", err)
		}
	}

	w.write(olivia, update("problems/p1", map[string]any{"budget": 1000, "budgetPer": "week"}))
	says(0, 0, time.Time{})
	first := w.now()
	works(cc, 600)
	says(600, 600, time.Time{})
	w.advance(3 * day)
	works(bob, 500)
	free := first.Add(7 * day).Truncate(time.Minute)
	if free.Before(first.Add(7 * day)) {
		free = free.Add(time.Minute)
	}
	says(1100, 1100, free)
	more := "1100 of its 1000 tokens in the last 7 days; there is more from " + free.Format("2006-01-02 15:04Z") + " on"
	overBudget(more)

	w.advance(free.Add(-time.Minute).Sub(w.now()))
	overBudget(more)
	w.advance(time.Minute)
	says(1100, 500, time.Time{})
	l := w.next(house)

	// What goes on counts as far as it has got. While that is all of it, nobody can say
	// when there is more.
	if _, err := w.desk.Heartbeat(ctx, house, l.Task, "", 1200); err != nil {
		t.Fatal(err)
	}
	says(2300, 1700, time.Time{})
	if _, err := w.desk.Next(ctx, cc, "p1"); !errors.Is(err, ErrOverBudget) ||
		err.Error() != "over budget: problem p1 has spent 1700 of its 1000 tokens in the last 7 days; its owner can raise its budget" {
		t.Fatalf("while a lease has spent all of it: %v", err)
	}

	// If it doesn't renew any more, all there ever was counts again, and a person is asked.
	w.write(olivia, dataapi.BatchWrite{Op: "update", Path: "problems/p1", Data: map[string]any{}, UpdateMask: []string{"budgetPer"}})
	st := w.feed(&olivia, Caller{Person: "olivia"}, "p1", nil)
	if st.BudgetPer != "" || st.BudgetSpent != 0 || !st.BudgetFreeAt.IsZero() || len(st.Attention) != 1 || st.Attention[0].Reason != NeedsBudgetSpent {
		t.Fatalf("for all there ever was: %+v", st)
	}
}

// renews gives a problem what was spent on it so far as its budget for each day. Then ask
// gets nothing new until that is a day old, whatever it was spent on. The budget is what
// it was after that.
func (w *world) renews(problem string, ask func() error) {
	w.t.Helper()
	ctx := context.Background()
	path := "problems/" + problem
	was := w.get(path)
	feed := func() Status { return w.feed(&asOlivia, Caller{Person: "olivia"}, problem, nil) }
	n := feed().Tokens
	w.write(olivia, update(path, map[string]any{"budget": n, "budgetPer": "day"}))
	st := feed()
	if n == 0 || st.BudgetSpent != n || st.BudgetFreeAt.IsZero() {
		w.t.Fatalf("%d of %d are spent, with more from %s on", st.BudgetSpent, n, st.BudgetFreeAt)
	}
	// It is the same count that a person's limit for an agent goes by, whatever it was
	// spent on: the problem's is all that these people's agents took.
	var agents int64
	for _, person := range []string{"alice", "bob", "olivia"} {
		u, err := w.desk.usedOf(ctx, person, w.now())
		if err != nil {
			w.t.Fatal(err)
		}
		for _, costs := range u.costs {
			agents += inAll(costs)
		}
	}
	if agents != n {
		w.t.Errorf("people's agents took %d by their own limits' count, of %d on the problem", agents, n)
	}
	// What the desk goes by when it gives out a change to make, or tests to write.
	affords := func() error {
		p, err := w.desk.problem(ctx, problem)
		if err != nil {
			return err
		}
		held, _, err := w.desk.leased(ctx, Caller{}, problem, w.now())
		if err != nil {
			return err
		}
		releases, err := w.desk.releases(ctx, problem)
		if err != nil {
			return err
		}
		return w.desk.affords(ctx, p, held, releases, w.now())
	}
	says := fmt.Sprintf("over budget: problem %s has spent %d of its %d tokens in the last 24 hours; there is more from %s on",
		problem, n, n, st.BudgetFreeAt.Format("2006-01-02 15:04Z"))
	for range 2 {
		for what, ask := range map[string]func() error{"it asks": ask, "somebody else asks": affords} {
			if err := ask(); !errors.Is(err, ErrOverBudget) || err.Error() != says {
				w.t.Errorf("%s at %s, and gets %v; want %q", what, w.now(), err, says)
			}
		}
		w.advance(st.BudgetFreeAt.Add(-time.Minute).Sub(w.now()))
	}
	w.advance(time.Minute)
	if err := errors.Join(ask(), affords()); err != nil {
		w.t.Errorf("a day later: %v", err)
	}
	data := map[string]any{}
	if budget, ok := was["budget"]; ok {
		data["budget"] = budget
	}
	w.write(olivia, dataapi.BatchWrite{Op: "update", Path: path, Data: data, UpdateMask: []string{"budget", "budgetPer"}})
}

// Where only the owner's side counts, what members and their agents say they took stops
// nobody, and stays to be seen.
func TestBudgetCountsTheOwner(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	costs := []cost{{900, now, "olivia"}, {80, now, "agent:house"}, {5000, now, "alice"}, {7, now.Add(-48 * time.Hour), "olivia"}}
	for _, c := range []struct {
		counts, per string
		want        int64
	}{{"owner", "", 987}, {"owner", "day", 980}, {"everyone", "", 5987}, {"", "", 5987}} {
		p := problemOf("p", map[string]any{"owner": "olivia", "budget": 1000.0, "budgetPer": c.per, "budgetCounts": c.counts})
		if n := inAll(p.counting(costs, now)); n != c.want || (p.within(costs, now) == nil) != (c.want < 1000) {
			t.Errorf("%q per %q: %d count, want %d; %v", c.counts, c.per, n, c.want, p.within(costs, now))
		}
	}

	w := newWorld(t)
	ctx := context.Background()
	w.write(olivia, update("problems/p1", map[string]any{"budget": 1000, "budgetCounts": "owner"}))
	checkSchema(t, "problems", w.written("problems/p1").Data)
	took := func(c Caller, tokens int64) {
		t.Helper()
		if _, err := w.desk.Release(ctx, c, w.next(c).Task, WhyOutOfTime, "", tokens); err != nil {
			t.Fatal(err)
		}
		w.advance(time.Second)
	}
	says := func(tokens, counts int64, reasons ...string) {
		t.Helper()
		st := w.feed(&olivia, Caller{Person: "olivia"}, "p1", func(st Status) bool { return st.Tokens == tokens })
		var got []string
		for _, a := range st.Attention {
			got = append(got, a.Reason)
		}
		if st.BudgetCounts != "owner" || st.BudgetSpent != counts || !slices.Equal(got, reasons) {
			t.Fatalf("%d of %d count for %q, and it needs %q; want %d, %q", st.BudgetSpent, st.Tokens, st.BudgetCounts, got, counts, reasons)
		}
	}
	took(Caller{Person: "alice", Agent: "cc"}, 999999)
	says(999999, 0)
	took(Caller{Agent: "house"}, 850)
	says(1000849, 850, NeedsBudgetLow)
	took(Caller{Person: "olivia", Agent: "cc"}, 150)
	says(1000999, 1000, NeedsBudgetSpent)
	if _, err := w.desk.Next(ctx, bob, "p1"); !errors.Is(err, ErrOverBudget) {
		t.Fatalf("bob: %v", err)
	}
}
