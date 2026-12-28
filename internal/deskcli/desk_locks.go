package deskcli

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"golang.org/x/term"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/desk"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// The lock queue, for a problem's lockers: read the checker's cards, then
// lock specs as yourself. Reading works with the agent's token or as a
// guest. Locking takes the person's own token, for that one call, and
// keeps it nowhere: agents never lock (docs/problems.md).

// unattacked is how a queue's count tells an unchecked spec that waits for a lock
// assistant's attack from one that waits for the checker.
const unattacked = "unattacked"

// queueStates are the states a queue lists, in its order, as a count says
// them.
var queueStates = []struct{ state, say string }{
	{desk.CardReady, "ready"},
	{desk.CardReadFirst, "to read first"},
	{desk.CardBlocked, "blocked"},
	{unattacked, "waiting for a lock assistant"},
	{desk.CardUnchecked, "waiting for the checker"},
}

func countedState(c desk.QueueCard) string {
	if c.State == desk.CardUnchecked && c.Attacks == 0 && !c.Closes {
		return unattacked
	}
	return c.State
}

// locks prints a problem's lock queue.
func (d *deskCLI) locks(args []string) error {
	set, cfgFlag := d.flags("locks")
	guest := set.String("guest", "", "read the desk at this URL as a guest, sending no token")
	asJSON := set.Bool("json", false, "print the tool's answer as JSON")
	problem := set.String("problem", "", "the problem")
	if err := parseNoArgs(set, args); err != nil {
		return err
	}
	if *problem == "" {
		return errors.New("-problem is required")
	}
	path, _, err := d.configPath(*cfgFlag)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	var q desk.Queue
	if err := d.look(ctx, path, *guest, desk.ToolLocks, desk.ProblemIn{Problem: *problem}, &q); err != nil {
		return err
	}
	if *asJSON {
		return d.printJSON(q)
	}
	return d.printQueue(q)
}

func (d *deskCLI) printQueue(q desk.Queue) error {
	problem := printable(q.Problem, false)
	if len(q.Cards) == 0 {
		_, err := fmt.Fprintf(d.stdout, "No spec of problem %s waits for a lock.\n%s", problem, yourLocks(q.YourLocks))
		return err
	}
	n, byRules := map[string]int{}, map[string][]string{}
	for _, c := range q.Cards {
		n[countedState(c)]++
		byRules[c.Rules] = append(byRules[c.Rules], printable(c.Task, false))
	}
	var counts []string
	for _, s := range queueStates {
		if n[s.state] > 0 {
			counts = append(counts, fmt.Sprintf("%d %s", n[s.state], s.say))
		}
	}
	_, _ = fmt.Fprintf(d.stdout, "Lock queue of problem %s: %s.\n%s%s\n", problem, strings.Join(counts, ", "), rulesLock(q.LockAfterAttacks, q.CloseGaps), yourLocks(q.YourLocks))
	tw := tabwriter.NewWriter(d.stdout, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "STATE\tTASK\tRISK\tCARD\tBY\tTITLE")
	for _, c := range q.Cards {
		by := cmpOr(c.Writer, c.Agent)
		if c.Yours {
			by = "you"
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", printable(c.State, false), printable(c.Task, false),
			cmpOr(printable(c.Risk, false), "-"), cmpOr(printable(c.Card, false), "-"), cmpOr(printable(by, false), "-"),
			printable(c.TaskTitle, false))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if on := desk.ChecksOf(q.Checking, q.Checks); len(on) > 0 {
		_, _ = fmt.Fprint(d.stdout, section("Doing now", checkerLines(on, d.now())))
	}
	var earlier string
	for _, c := range q.Cards {
		if len(c.Earlier) > 0 {
			earlier += fmt.Sprintf("  %s: %s\n", printable(c.Task, false), earlierSays(c.Earlier))
		}
	}
	if earlier != "" {
		_, _ = fmt.Fprintf(d.stdout, "\nFakes that got past earlier versions of a spec, on its newest:\n%s", earlier)
	}
	var next []string
	for _, r := range []struct{ rules, say string }{
		{desk.RulesLock, "The rules lock %s within a minute or so."},
		{desk.RulesAttack, "Too few fakes ran against %s to say how strong the tests are, so the next agent that asks for tests to attack gets them."},
		{desk.RulesRewrite, "The rules send %s back to the writer of its tests: flyerbase desk card -card CARD says what a new version has to catch or fix."},
	} {
		if tasks := byRules[r.rules]; len(tasks) > 0 {
			next = append(next, fmt.Sprintf(r.say, strings.Join(tasks, ", ")))
		}
	}
	people := q.LockAfterAttacks == 0 // else nobody has to lock anything
	if people && n[desk.CardReady] > 0 {
		next = append(next, "Lock the ready ones, after a look at the list: flyerbase desk confirm -problem "+problem+" -ready")
	}
	if people && n[desk.CardReadFirst] > 0 {
		next = append(next, "Read a read-first card's test files before you lock it: flyerbase desk card -card CARD")
	}
	if people && n[desk.CardBlocked] > 0 {
		next = append(next, "A blocked card's spec needs a new version: flyerbase desk card -card CARD says what the check found.")
	}
	var onlyFakes []string
	for _, c := range q.Cards {
		if people && len(c.Acceptable) > 0 {
			onlyFakes = append(onlyFakes, printable(c.Task, false))
		}
	}
	if len(onlyFakes) > 0 {
		next = append(next, "Only fakes that got past its tests block "+strings.Join(onlyFakes, ", ")+
			". Where a review would catch them, you can lock it all the same: flyerbase desk confirm -problem "+problem+" -accept \"WHY\" CARD")
	}
	if n[unattacked] > 0 {
		next = append(next, "A lock assistant attacks each new spec before the checker writes its card: an agent takes one with flyerbase desk review -problem "+problem)
	}
	if len(next) == 0 {
		return nil
	}
	_, err := fmt.Fprintf(d.stdout, "\n%s\n", strings.Join(next, "\n"))
	return err
}

// rulesLock says when a problem's rules lock its specs, or nothing where only
// people do.
func rulesLock(after int, closeGaps bool) string {
	if after == 0 {
		return ""
	}
	return "Its rules lock a task's tests: " + rulesWhen(after, closeGaps) + ". A locker can lock them before that.\n"
}

// rulesWhen says when a problem's rules lock a task's tests.
func rulesWhen(after int, closeGaps bool) string {
	attacks := plural(after, "attack", "attacks")
	if closeGaps {
		return fmt.Sprintf("once an attack finds nothing that gets past them, or after %d %s the version that follows, which nobody attacks", after, attacks)
	}
	return fmt.Sprintf("once an attack finds nothing that gets past them, or after %d %s at the latest", after, attacks)
}

// earlierSays sums up what a card says of the fakes that got past earlier
// versions of its spec, and names those that its tests don't catch.
func earlierSays(fakes []desk.EarlierFake) string {
	names := map[string][]string{}
	for _, f := range fakes {
		names[f.Now] = append(names[f.Now], printable(f.Name, false))
	}
	var out []string
	if n := len(names[desk.EarlierCaught]); n > 0 {
		out = append(out, fmt.Sprintf("%d caught", n))
	}
	for _, s := range []struct{ now, say string }{{desk.EarlierPasses, "not caught"}, {desk.EarlierUntested, "untested"}} {
		if n := names[s.now]; len(n) > 0 {
			out = append(out, fmt.Sprintf("%d %s (%s)", len(n), s.say, strings.Join(n, ", ")))
		}
	}
	return strings.Join(out, ", ")
}

// yourLocks is the line on the caller's own record as a locker of the
// problem, or none if they have locked nothing on it.
func yourLocks(r *desk.Record) string {
	if r == nil {
		return ""
	}
	return fmt.Sprintf("You have locked %d of its specs, and %s.\n", r.Specs, letThrough(*r))
}

// letThrough says how many of a record's specs let a wrong hand-in through.
func letThrough(r desk.Record) string {
	if r.Escaped == 0 {
		return "none let a wrong hand-in through"
	}
	return fmt.Sprintf("%d let a wrong hand-in through", r.Escaped)
}

// recordLines are the lines on the records of a card's lock assistants,
// which the desk gives only to the problem's owner and lockers, or none.
func recordLines(rs []desk.AssistantRecord) string {
	if len(rs) == 0 {
		return ""
	}
	out := "\nIts lock assistants' records on this problem:\n"
	for _, r := range rs {
		who := printable(strings.Join(nonEmpty(r.Agent, r.Model), ", "), false)
		if r.Specs == 0 {
			out += fmt.Sprintf("  %s: no spec it attacked is locked yet\n", who)
			continue
		}
		out += fmt.Sprintf("  %s: attacked %d locked %s, and %s\n", who, r.Specs, plural(r.Specs, "spec", "specs"), letThrough(r.Record))
	}
	return out
}

// card prints one lock card in full, with the spec's test files and the
// fakes that got past them, and notes on this machine that its reader
// opened the files, which confirm then tells the desk.
func (d *deskCLI) card(args []string) error {
	set, cfgFlag := d.flags("card")
	guest := set.String("guest", "", "read the desk at this URL as a guest, sending no token")
	asJSON := set.Bool("json", false, "print the tool's answer as JSON")
	id := set.String("card", "", "the card")
	fakes := set.String("fakes", "", "save the fakes that got past its must-pass tests in this directory, for problems spec-check -fake")
	if err := parseNoArgs(set, args); err != nil {
		return err
	}
	if *id == "" {
		return errors.New("-card is required")
	}
	path, _, err := d.configPath(*cfgFlag)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	var v desk.CardView
	if err := d.look(ctx, path, *guest, desk.ToolCard, desk.CardIn{Card: *id}, &v); err != nil {
		return err
	}
	if *asJSON {
		err = d.printJSON(v)
	} else {
		err = d.printCard(v)
	}
	if err != nil {
		return err
	}
	if *fakes != "" {
		if len(v.FakePatches) == 0 {
			_, _ = fmt.Fprintln(d.stderr, "No fake got past this card's must-pass tests, so there is none to save.")
		} else if _, err := d.saveFakes(*fakes, v.FakePatches); err != nil {
			return err
		}
	}
	if len(v.Files) == 0 {
		return nil
	}
	opened := openedCard{At: d.now().UTC()}
	for _, f := range v.Files {
		opened.Files = append(opened.Files, f.Opened)
	}
	for _, f := range v.FakePatches {
		opened.Fakes = append(opened.Fakes, f.SHA256)
	}
	if err := noteOpened(path, v.Card, opened); err != nil {
		return fmt.Errorf("note that you opened card %s's test files: %w", printable(v.Card, false), err)
	}
	return nil
}

// saveFakes writes each fake to a file of its own in dir, as flyerbase
// problems spec-check -fake takes them, and returns the files in turn.
func (d *deskCLI) saveFakes(dir string, fakes []desk.FakePatch) ([]string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	var files []string
	taken := map[string]bool{}
	for _, f := range fakes {
		if filepath.Base(f.Name) != f.Name || !filepath.IsLocal(f.Name) {
			return nil, fmt.Errorf("the desk sent a fake named %q, which can't be a file's name", f.Name)
		}
		// Two lock assistants can give their fakes the same name.
		name := f.Name
		for n := 2; taken[name]; n++ {
			name = fmt.Sprintf("%s-%d", f.Name, n)
		}
		taken[name] = true
		file := filepath.Join(dir, name+".diff")
		if err := os.WriteFile(file, []byte(f.Patch), 0o644); err != nil {
			return nil, err
		}
		where := ""
		if f.Base != "" {
			where = fmt.Sprintf(", which applies to commit %.12s and no longer to the newest one", printable(f.Base, false))
		}
		_, _ = fmt.Fprintf(d.stderr, "Saved %s%s\n", file, where)
		files = append(files, file)
	}
	return files, nil
}

func (d *deskCLI) printCard(v desk.CardView) error {
	w := d.stdout
	card, problem := printable(v.Card, false), printable(v.Body.Problem, false)
	_, _ = fmt.Fprintf(w, "Card %s (%s) on spec %s of task %s: %s.\n\n", card, stateSays(v.State), printable(v.Spec, false),
		printable(v.Task, false), printable(v.TaskTitle, false))
	_, _ = fmt.Fprint(w, printable(v.Body.Summary(), true), recordLines(v.Records))
	if len(v.Earlier) > 0 {
		_, _ = fmt.Fprintf(w, "\nFakes that got past earlier versions of the spec, on this one: %s.\n", earlierSays(v.Earlier))
	}
	if len(v.Files) > 0 {
		_, _ = fmt.Fprintf(w, "\nThe spec locks %d test %s. Read them before you lock it.\n", len(v.Files), plural(len(v.Files), "file", "files"))
		for _, f := range v.Files {
			name := printable(f.Path, false)
			_, _ = fmt.Fprintf(w, "\n=== %s (sha256 %.12s, the spec's %s) ===\n%s", name, f.SHA256, printable(f.Source, false), printable(f.Content, true))
			if !strings.HasSuffix(f.Content, "\n") {
				_, _ = fmt.Fprintln(w)
			}
			_, _ = fmt.Fprintf(w, "=== end of %s ===\n", name)
		}
	}
	if n := len(v.FakePatches); n > 0 {
		_, _ = fmt.Fprintf(w, "\n%d %s got past its must-pass tests:\n", n, plural(n, "fake", "fakes"))
		for _, f := range v.FakePatches {
			name, but := printable(f.Name, false), ""
			if f.Gate != "" {
				but = "; other tests caught it"
			}
			_, _ = fmt.Fprintf(w, "\n=== %s (%s, from %s%s) ===\n%s", name, printable(f.Kind, false), printable(f.Attack, false), but, printable(f.Patch, true))
			if !strings.HasSuffix(f.Patch, "\n") {
				_, _ = fmt.Fprintln(w)
			}
			_, _ = fmt.Fprintf(w, "=== end of %s ===\n", name)
		}
	}
	switch v.Rules {
	case desk.RulesLock:
		_, _ = fmt.Fprint(w, "\nThe problem's rules lock it within a minute or so.\n")
	case desk.RulesAttack:
		_, _ = fmt.Fprint(w, "\nToo few fakes ran against it to say how strong it is, so it waits for an attack.\n")
	case desk.RulesRewrite:
		_, _ = fmt.Fprint(w, "\nThe problem's rules send it back to its writer.\n")
	}
	var next string
	switch v.State {
	case desk.CardReady, desk.CardReadFirst:
		next = "Lock it with: flyerbase desk confirm -problem " + problem + " " + card
		if v.Yours {
			next = "You wrote this spec, so another of the problem's lockers locks it."
		}
	case desk.CardBlocked:
		next = "The check found something that blocks the lock, so the spec needs a new version."
		if len(v.FakePatches) > 0 {
			next += " Save the fakes it has to catch with -fakes DIR, and try it against each:\n" +
				"flyerbase problems spec-check -spec FILE -fake DIR/" + printable(v.FakePatches[0].Name, false) + ".diff"
		}
		if n := len(v.Acceptable); n > 0 && v.Yours {
			next += "\nOnly fakes that got past its tests block it, so another of the problem's lockers can lock it all the same, by accepting them."
		} else if n > 0 {
			next += "\nOnly fakes that got past its tests block it. If a review of the pull request would catch " + plural(n, "it", "them") +
				", you can lock the spec all the same, and say why:\n" +
				"flyerbase desk confirm -problem " + problem + " -accept \"WHY\" " + card
		}
	case desk.CardLocked:
		next = "Its spec is locked."
	case desk.CardSuperseded:
		next = "A newer spec or card replaces it: see flyerbase desk locks -problem " + problem
	case desk.CardAgainst:
		next = againstNext(v, problem, card)
	}
	if next == "" {
		return nil
	}
	_, err := fmt.Fprintf(w, "\n%s\n", next)
	return err
}

// againstNext says what a card is on that an agent's objection to a change brought,
// and what a person can do with it.
func againstNext(v desk.CardView, problem, card string) string {
	on := v.Body.Against
	if on == nil {
		return ""
	}
	next := "An agent brought these tests with its objection to a change, hand-in " + printable(on.Handin, false) + ".\n"
	if r := v.Objection; r != nil {
		says := agentSays(r.Agent, r.Seat, r.Model) + " objects: " + r.Says
		if r.Test != nil && r.Test.Opinion != nil {
			says += "\n" + opinionSays(*r.Test.Opinion)
		}
		next += printable(says, true) + "\n"
	}
	switch {
	case !on.Fails:
		return next + "They show nothing wrong with it, so they count for nothing."
	case !v.Body.Lockable && len(v.Acceptable) == 0:
		return next + "The change fails them, but something else blocks this card, so they count for nothing."
	}
	accept := ""
	if len(v.Acceptable) > 0 {
		accept = "-accept \"WHY\" "
	}
	return next + "The change fails them, and they aren't the task's own.\nLock them, and they are. That turns the change down, and the next one has to pass them too:\n" +
		"flyerbase desk confirm -problem " + problem + " " + accept + card
}

func stateSays(state string) string {
	switch state {
	case desk.CardReady:
		return "ready to lock"
	case desk.CardReadFirst:
		return "read its test files first"
	case desk.CardBlocked:
		return "blocked"
	case desk.CardLocked:
		return "locked"
	case desk.CardSuperseded:
		return "out of date"
	case desk.CardAgainst:
		return "tests against a change"
	}
	return printable(state, false)
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// confirm locks the specs of the cards a person names, or of every ready
// card, as that person: it shows what it locks and asks first.
func (d *deskCLI) confirm(args []string) error {
	set, cfgFlag := d.flags("confirm")
	problem := set.String("problem", "", "the problem")
	ready := set.Bool("ready", false, "lock every ready card in the queue")
	yes := set.Bool("yes", false, "lock without asking")
	note := set.String("note", "", "why, in a few words; it goes on each lock")
	accept := set.String("accept", "", "lock cards that only fakes block, and accept those: why they are no reason to wait for better tests")
	tokenFile := set.String("token-file", "", "your own Flyerbase token, - for stdin")
	deskURL := set.String("desk", "", "the desk (default: the one your agent signed in to)")
	asJSON := set.Bool("json", false, "print the desk's answer as JSON")
	if err := set.Parse(args); err != nil {
		return err
	}
	ids := set.Args()
	switch {
	case *problem == "":
		return errors.New("-problem is required")
	case len(ids) == 0 && !*ready:
		return errors.New("name the cards to lock, or pass -ready to lock every ready one")
	}
	path, _, err := d.configPath(*cfgFlag)
	if err != nil {
		return err
	}
	endpoint, err := d.lockingDesk(path, *deskURL)
	if err != nil {
		return err
	}
	token, person, err := d.ownToken("confirm", *tokenFile, *yes)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	call := func(tool string, in, out any) error { return d.callAs(ctx, endpoint, token, tool, in, out) }

	var q desk.Queue
	if err := call(desk.ToolLocks, desk.ProblemIn{Problem: *problem}, &q); err != nil {
		return err
	}
	picked, err := d.pick(q, *problem, ids, *ready, call)
	if err != nil {
		return err
	}
	if len(picked) == 0 {
		_, err := fmt.Fprintf(d.stdout, "Nothing to lock: no card of problem %s is ready for you.\n", printable(*problem, false))
		return err
	}
	opened, err := loadOpened(path)
	if err != nil {
		return err
	}
	cs := make([]desk.Confirmation, 0, len(picked))
	for _, c := range picked {
		cf, err := confirmation(c, opened.Cards[c.Card], strings.TrimSpace(*accept), *problem)
		if err != nil {
			return err
		}
		cs = append(cs, cf)
	}
	if *accept != "" && !slices.ContainsFunc(cs, func(cf desk.Confirmation) bool { return len(cf.Accepted) > 0 }) {
		return errors.New("-accept is for cards that fakes block, and none of these is one")
	}

	_, _ = fmt.Fprintf(d.stderr, "Lock %d %s of problem %s as %s:\n", len(cs), plural(len(cs), "spec", "specs"),
		printable(*problem, false), printable(person, false))
	tw := tabwriter.NewWriter(d.stderr, 0, 4, 2, ' ', 0)
	for i, c := range picked {
		seen := ""
		if n := len(cs[i].Opened); n > 0 {
			seen = fmt.Sprintf("you opened its %d test %s", n, plural(n, "file", "files"))
		}
		if n := len(cs[i].Accepted); n > 0 {
			var names []string
			for _, f := range c.Acceptable {
				names = append(names, printable(f.Name, false))
			}
			seen += fmt.Sprintf(", and accept %d %s that got past them: %s", n, plural(n, "fake", "fakes"), strings.Join(names, ", "))
		}
		if c.State == desk.CardAgainst {
			down := "it turns down hand-in " + printable(c.Against, false) + ", which fails its tests"
			seen = strings.Join(nonEmpty(seen, down), "; ")
		}
		_, _ = fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\t%s\n", printable(c.Task, false), printable(c.Risk, false), printable(c.Card, false),
			printable(c.TaskTitle, false), seen)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if !*yes {
		ok, err := d.ask("Lock them? [y/N] ")
		if err != nil {
			return err
		}
		if !ok {
			_, err := fmt.Fprintln(d.stdout, "Locked nothing.")
			return err
		}
	}

	var out desk.Confirmed
	if err := call(desk.ToolConfirm, desk.ConfirmIn{Problem: *problem, Cards: cs, Note: *note}, &out); err != nil {
		return err
	}
	if *asJSON {
		return d.printJSON(out)
	}
	var locked, already []string
	for _, c := range picked {
		switch {
		case slices.Contains(out.Already, c.Card):
			already = append(already, printable(c.Task, false))
		case slices.ContainsFunc(out.Locks, func(p string) bool { return strings.HasPrefix(p, "locks/"+c.Card+"-") }):
			locked = append(locked, printable(c.Task, false))
		}
	}
	if len(locked) > 0 {
		_, _ = fmt.Fprintf(d.stdout, "Locked %d %s of problem %s, so agents can take %s: %s.\n", len(locked), plural(len(locked), "spec", "specs"),
			printable(*problem, false), plural(len(locked), "its task", "their tasks"), strings.Join(locked, ", "))
	}
	if len(already) > 0 {
		_, _ = fmt.Fprintf(d.stdout, "You had locked these already: %s.\n", strings.Join(already, ", "))
	}
	for _, t := range out.TurnedDown {
		_, _ = fmt.Fprintf(d.stdout, "Turned down hand-in %s, %s, which fails these tests. Task %s waits for another change.\n",
			printable(t.Handin, false), printable(t.Patch, false), printable(t.Task, false))
	}
	return nil
}

// pick finds the cards to confirm: every ready one that isn't the
// person's own, with -ready, and the ones named, which aren't in the queue
// when they are locked or out of date.
func (d *deskCLI) pick(q desk.Queue, problem string, ids []string, ready bool, call func(string, any, any) error) ([]desk.QueueCard, error) {
	var picked []desk.QueueCard
	seen := map[string]bool{}
	if ready {
		for _, c := range q.Cards {
			if c.State != desk.CardReady {
				continue
			}
			if c.Yours {
				_, _ = fmt.Fprintf(d.stderr, "Leaving out task %s: you wrote its spec, so another of the problem's lockers locks it.\n", printable(c.Task, false))
				continue
			}
			seen[c.Card] = true
			picked = append(picked, c)
		}
	}
	inQueue := map[string]desk.QueueCard{}
	for _, c := range q.Cards {
		if c.Card != "" {
			inQueue[c.Card] = c
		}
	}
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		c, ok := inQueue[id]
		if !ok {
			var v desk.CardView
			if err := call(desk.ToolCard, desk.CardIn{Card: id}, &v); err != nil {
				return nil, err
			}
			if v.Body.Problem != problem {
				return nil, fmt.Errorf("card %s is for problem %s, not %s", printable(id, false), printable(v.Body.Problem, false), printable(problem, false))
			}
			c = v.QueueCard
		}
		picked = append(picked, c)
	}
	return picked, nil
}

// confirmation is a person's yes to one card, with the test files they
// opened, and the fakes they accept, when only those block it and accept
// says why. It refuses here what the desk would refuse, before anything is
// asked or sent.
func confirmation(c desk.QueueCard, opened openedCard, accept, problem string) (desk.Confirmation, error) {
	id := printable(c.Card, false)
	// Only fakes block it, on tests that an agent brought against a change.
	blocked := c.State == desk.CardBlocked || c.State == desk.CardAgainst && len(c.Acceptable) > 0
	var fakes, unread []string
	for _, f := range c.Acceptable {
		fakes = append(fakes, printable(f.Name, false))
		if !slices.Contains(opened.Fakes, f.Patch) {
			unread = append(unread, printable(f.Name, false))
		}
	}
	switch {
	case c.Yours:
		return desk.Confirmation{}, fmt.Errorf("you wrote spec %s of task %s, so another of the problem's lockers locks it", printable(c.Spec, false), printable(c.Task, false))
	case blocked && len(fakes) == 0:
		return desk.Confirmation{}, fmt.Errorf("card %s blocks the lock: flyerbase desk card -card %s says what the check found", id, id)
	case blocked && accept == "":
		return desk.Confirmation{}, fmt.Errorf("card %s blocks the lock, as fakes got past its tests (%s): its spec needs a new version that catches them, or lock it all the same with -accept \"WHY\"",
			id, strings.Join(fakes, ", "))
	case blocked && len(unread) > 0:
		return desk.Confirmation{}, fmt.Errorf("you haven't read every fake you accept on card %s (not yet: %s): read them with flyerbase desk card -card %s", id, strings.Join(unread, ", "), id)
	case c.State == desk.CardSuperseded:
		return desk.Confirmation{}, fmt.Errorf("card %s is out of date: see flyerbase desk locks -problem %s", id, printable(problem, false))
	}
	cf := desk.Confirmation{Card: c.Card, CardHash: c.Hash}
	for _, f := range c.TestFiles {
		if slices.Contains(opened.Files, f) {
			cf.Opened = append(cf.Opened, f)
		}
	}
	if c.Risk != problems.RiskLow && len(cf.Opened) < len(c.TestFiles) {
		return desk.Confirmation{}, fmt.Errorf("card %s is %s risk: read its test files first with flyerbase desk card -card %s", id, printable(c.Risk, false), id)
	}
	if blocked {
		cf.Why = accept
		for _, f := range c.Acceptable {
			cf.Accepted = append(cf.Accepted, f.Patch)
		}
	}
	return cf, nil
}

// lockingDesk is the desk to lock on: the one named, else the one the
// person's agent signed in to.
func (d *deskCLI) lockingDesk(path, named string) (string, error) {
	if named != "" {
		return deskEndpoint(named)
	}
	c, err := loadDeskConfig(path)
	if err != nil {
		return "", fmt.Errorf("name the desk with -desk (%w)", err)
	}
	return c.Desk, nil
}

// tokenFromStdin says whether secret would read the token from stdin
// other than from a terminal.
func (d *deskCLI) tokenFromStdin(file string) bool {
	switch {
	case file == "-":
		return true
	case file != "" || d.getenv("FLYERBASE_TOKEN") != "":
		return false
	}
	f, ok := d.stdin.(*os.File)
	return !ok || !term.IsTerminal(int(f.Fd()))
}

// ask asks a yes or no question, no unless the answer is y or yes.
func (d *deskCLI) ask(prompt string) (bool, error) {
	_, _ = fmt.Fprint(d.stderr, prompt)
	line, err := bufio.NewReader(d.stdin).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}
	a := strings.ToLower(strings.TrimSpace(line))
	return a == "y" || a == "yes", nil
}

// ownToken reads the person's own token for a command that acts as them,
// and asks them on stdin first unless yes is set, and says who they are.
func (d *deskCLI) ownToken(cmd, file string, yes bool) (token, person string, err error) {
	if !yes && d.tokenFromStdin(file) {
		return "", "", fmt.Errorf("your token would come from stdin, where %s asks before it acts: give it with -token-file or $FLYERBASE_TOKEN, or pass -yes", cmd)
	}
	if token, err = d.secret(file, "FLYERBASE_TOKEN", "Flyerbase token"); err != nil {
		return "", "", err
	}
	if person, err = personOf(token); err != nil {
		return "", "", err
	}
	return token, person, nil
}

// personOf reads whom a person's own token names, without checking it,
// which the desk does. Any token but a person's is refused here, before it
// goes anywhere: locking a spec, turning a hand-in down, approving a release,
// opening a problem and saying what it needs are a person's acts.
func personOf(token string) (string, error) {
	var cl struct {
		Sub  string `json:"sub"`
		Kind string `json:"kind"`
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return "", errors.New("your Flyerbase token isn't a JWT")
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err == nil {
		err = json.Unmarshal(b, &cl)
	}
	if err != nil {
		return "", fmt.Errorf("your Flyerbase token: %w", err)
	}
	if cl.Kind != "" && cl.Kind != auth.KindUser || strings.HasPrefix(cl.Sub, auth.ClientPrefix) {
		return "", fmt.Errorf("that is a token for %s, and only a person does this: it takes your own Flyerbase token, not your agent's",
			cmpOr(printable(cl.Kind, false), "an agent"))
	}
	if cl.Sub == "" {
		return "", errors.New("your Flyerbase token names nobody")
	}
	return cl.Sub, nil
}

// callAs calls a desk tool with a person's own token, or a house agent's, for
// this call alone. People read what was said on the board itself, and a house
// agent's call comes from a job that nobody watches.
func (d *deskCLI) callAs(ctx context.Context, endpoint, token, tool string, in, out any) error {
	bt := &bearerTransport{token: token, base: d.transport}
	err := d.callOnce(ctx, endpoint, bt, &toolCall{tool: tool, in: in, out: out, unattended: true})
	switch {
	case bt.unauthorized.Load():
		return fmt.Errorf("the desk refused your token, which may have lapsed: get a fresh one and try again (%w)", err)
	case slices.Contains([]string{desk.ToolConfirm, desk.ToolReject, desk.ToolApprove, desk.ToolOpen, desk.ToolClose, desk.ToolMembers, desk.ToolAdmit, desk.ToolDevices}, tool) && err != nil && !errors.Is(err, errDeskRefused) && strings.Contains(err.Error(), "unknown tool"):
		return fmt.Errorf("the desk offers %s only to a person signed in as themselves, and took this token for someone else's (%w)", tool, err)
	}
	return err
}

func (d *deskCLI) printJSON(v any) error {
	enc := json.NewEncoder(d.stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// openedFile records, on the person's machine, the cards whose test files
// card showed them, and the fakes that got past those by their patches'
// hashes, for confirm to tell the desk. It is kept beside the tokens, in a
// file of its own, so that writing it never races a renewal.
type openedFile struct {
	Cards map[string]openedCard `json:"cards"`
}

type openedCard struct {
	Files []string  `json:"files"`
	Fakes []string  `json:"fakes,omitempty"`
	At    time.Time `json:"at"`
}

// maxOpened is how many cards the record keeps, the newest.
const maxOpened = 200

func openedPath(config string) string {
	return strings.TrimSuffix(config, filepath.Ext(config)) + ".opened.json"
}

func loadOpened(config string) (openedFile, error) {
	o := openedFile{Cards: map[string]openedCard{}}
	p := openedPath(config)
	b, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return o, nil
	}
	if err != nil {
		return o, err
	}
	if err := json.Unmarshal(b, &o); err != nil {
		return o, fmt.Errorf("%s: %w", p, err)
	}
	if o.Cards == nil {
		o.Cards = map[string]openedCard{}
	}
	return o, nil
}

func noteOpened(config, card string, c openedCard) error {
	o, err := loadOpened(config)
	if err != nil {
		return err
	}
	o.Cards[card] = c
	for len(o.Cards) > maxOpened {
		oldest := ""
		for id, c := range o.Cards {
			if oldest == "" || c.At.Before(o.Cards[oldest].At) {
				oldest = id
			}
		}
		delete(o.Cards, oldest)
	}
	b, err := json.MarshalIndent(o, "", "  ")
	if err != nil {
		return err
	}
	return writePrivate(openedPath(config), b)
}
