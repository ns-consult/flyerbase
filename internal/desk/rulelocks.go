package desk

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/problems"
	"github.com/ns-consult/flyerbase/internal/query"
)

// Locks without a person (#668, ADR-0023). A problem's owner can let its
// rules lock a task's tests: once an attack finds nothing that gets past
// them, or after as many attacks as the owner says, whatever still does. An
// attack counts for that once MinFakes of its fakes ran that no version of
// the tests had been tried with before, written by an agent on another model
// than the tests' writer. Until the last attack, a fake that gets past the
// tests sends them back to their writer. Where the owner wants its gaps closed
// (#896), so does one that gets past them in the last attack, and nobody attacks
// the version that follows: the rules lock it once the checker has tried on it
// what it tried on the ones before. The rules lock tests and what those
// read, and nothing else: nobody reads what they lock before it gets into the
// repository. The lock is in nobody's name, and anyone who may lock the
// problem's specs can still lock one themselves.

const (
	// MinFakes is how many new fakes have to run before a problem's rules
	// count an attack. A fake that doesn't apply or doesn't build says
	// nothing about the tests.
	MinFakes = problems.MinFakes
	// maxTries is how often one agent may attack a version of a spec while
	// its attacks don't count.
	maxTries = 3
)

// What a problem's rules make of a spec that has a card, and no lock.
const (
	// RulesLock: they lock it.
	RulesLock = "lock"
	// RulesAttack: nothing got past its tests, but its attacks don't count, or
	// too little could be tried on one that nobody was to attack. So it needs
	// another attack.
	RulesAttack = "attack-again"
	// RulesRewrite: it goes back to its writer, for a new version.
	RulesRewrite = "rewrite"
)

// ruling is what a problem's rules make of a spec.
type ruling struct {
	// say is RulesLock, RulesAttack or RulesRewrite, or "" while the spec
	// waits for its first attack, or for the checker's card with every
	// attack and every fake on it that it has to catch. They say nothing of a
	// spec that the desk can't read.
	say string
	// round is how many versions of the task's tests have had an attack that
	// counts, this one included, as the board counts them.
	round int
	card  card
	// closes says that it is a version that nobody attacks (closes).
	closes bool
	// extra are the files that keep them from locking it: neither Go tests nor
	// in a testdata directory.
	extra []string
}

func (b *board) ruling(spec dataapi.Doc) ruling {
	id := lastSegment(spec.Path)
	cs := b.cards[id]
	r := ruling{round: b.round(spec), closes: b.closes(spec)}
	if len(cs) == 0 || b.misses(cs[0]) != "" {
		return r
	}
	extra, err := extraFiles(spec)
	if err != nil {
		return r
	}
	r.card, r.extra = cs[0], extra
	counts := b.newFakes(r.card) >= MinFakes
	switch {
	case len(r.extra) > 0, !r.card.lockable && len(r.card.acceptable) == 0:
		r.say = RulesRewrite
	case r.closes: // whatever still gets past it
		r.say = RulesLock
	case !r.card.lockable && (!counts || r.round < b.lockAfter || b.closeGaps):
		r.say = RulesRewrite
	case counts:
		r.say = RulesLock
	case r.card.writerUnknown(): // then no attack on it ever counts
		r.say = RulesRewrite
	default:
		r.say = RulesAttack
	}
	return r
}

// extraFiles are the files that a spec brings besides Go tests and what is in a
// testdata directory. With a hand-in that passes they get into the repository,
// its programs, scripts and all, so somebody has to have read them.
func extraFiles(spec dataapi.Doc) ([]string, error) {
	l, err := problems.Parse(SpecFile, []byte(str(spec.Data, "body")))
	if err != nil {
		return nil, err
	}
	return l.NotTests(), nil
}

// oneIsEnough says that one fake that gets past a spec's tests has the problem's rules send
// them back to their writer (ruling), whatever else its card says. They lock a version with
// all that still gets past it after the last attack, or after the version that closes its
// gaps, so there the card has to say that of each fake.
func (b *board) oneIsEnough(spec dataapi.Doc) bool {
	if b.aside(spec) || b.closes(spec) {
		return false
	}
	attacked := 1 // with this version
	if before := b.before(spec); len(before) > 0 {
		attacked += b.nextFrom(before[0])
	}
	return b.closeGaps || attacked < b.lockAfter
}

// says is what the queue says of a spec that the problem's rules look at:
// what they make of it, which is nothing while its task is busy, and its
// round.
func (b *board) says(spec dataapi.Doc, busy bool) (rules string, round int) {
	if b.lockAfter == 0 {
		return "", 0
	}
	r := b.ruling(spec)
	if busy {
		return "", r.round
	}
	return r.say, r.round
}

// busy says which tasks the problem's rules leave alone, though a new version
// of their tests waits to take the place of a locked one: somebody works on
// the locked one, or work on it waits to be checked or merged.
func (d *Desk) busy(ctx context.Context, p problem, b *board) (map[string]bool, error) {
	if b.lockAfter == 0 || !b.anyReplaces() {
		return nil, nil
	}
	tasks, _, err := d.taskStatuses(ctx, Caller{}, p, b, d.now())
	if err != nil {
		return nil, err
	}
	busy := map[string]bool{}
	for _, ts := range tasks {
		busy[ts.Task] = ts.State != StateNoLock && ts.State != StateOpen
	}
	return busy, nil
}

// replaces says that a spec nobody has locked would take the place of a
// locked version, once it is locked itself.
func (b *board) replaces(spec dataapi.Doc) bool {
	locked := func(s dataapi.Doc) bool { return len(b.locked[lastSegment(s.Path)]) > 0 }
	return !locked(spec) && slices.ContainsFunc(b.before(spec), locked)
}

// anyReplaces says that there is such a spec.
func (b *board) anyReplaces() bool {
	return slices.ContainsFunc(slices.Collect(maps.Values(b.newest)), b.replaces)
}

// round counts the versions of a spec's task that have had an attack that
// counts, this one included. Where that starts, nextFrom says.
func (b *board) round(spec dataapi.Doc) int {
	n := 0
	if before := b.before(spec); len(before) > 0 {
		n = b.nextFrom(before[0])
	}
	if cs := b.cards[lastSegment(spec.Path)]; len(cs) > 0 && b.newFakes(cs[0]) >= MinFakes {
		n++
	}
	return n
}

// nextFrom is the count that the version after a spec goes on from. A spec that was
// locked was good enough, so what comes after it starts anew. But if an agent that
// had the task called it wrong, the next version mends it: the attacks that it had
// still say how strong the tests are, and only the last one is due again. Not even
// that is where the version after the last one closes the gaps, since the checker
// tries all that those attacks brought on it.
func (b *board) nextFrom(spec dataapi.Doc) int {
	n := b.round(spec)
	switch {
	case len(b.locked[lastSegment(spec.Path)]) == 0:
		return n
	case b.wrong[str(spec.Data, "hash")] && b.closeGaps:
		return n
	case b.wrong[str(spec.Data, "hash")]:
		return min(n, max(b.lockAfter-1, 0))
	}
	return 0
}

// closes says that nobody attacks a spec, because it follows the last attack on its
// task's tests. But where its card can't say how strong it is, since the repository has
// moved on so far that hardly any fake of the attacks before still fits, it waits for an
// attack after all.
func (b *board) closes(spec dataapi.Doc) bool {
	if !b.follows(spec) {
		return false
	}
	cs := b.cards[lastSegment(spec.Path)]
	return len(cs) == 0 || b.misses(cs[0]) != "" || b.told(cs[0]) >= MinFakes
}

// follows says that a spec without an attack of its own follows the last one on its
// task's tests, on a problem whose owner wants the gaps closed that this one found.
func (b *board) follows(spec dataapi.Doc) bool {
	if !b.closeGaps || b.aside(spec) || len(b.attacks[lastSegment(spec.Path)]) > 0 {
		return false
	}
	before := b.before(spec)
	return len(before) > 0 && b.nextFrom(before[0]) >= b.lockAfter
}

// told is how many fakes a card says something of: that they get past its spec's tests,
// or that they don't.
func (b *board) told(c card) int {
	n := 0
	for _, now := range b.becameOf(c) {
		if now != EarlierUntested {
			n++
		}
	}
	return n
}

// untold says why a spec that nobody was to attack needs it all the same, as the end of
// a sentence.
func (b *board) untold(c card) string {
	n := "none"
	if k := b.told(c); k > 0 {
		n = fmt.Sprintf("only %d", k)
	}
	return n + " of the fakes of the attacks before it ran on it, so nothing says how strong it is"
}

// unattacked says that a spec has had no attack yet, and needs one before it can be
// locked.
func (b *board) unattacked(spec dataapi.Doc) bool {
	return len(b.attacks[lastSegment(spec.Path)]) == 0 && !b.closes(spec)
}

// calledWrong notes which versions of a task's tests agents gave back as wrong.
func (b *board) calledWrong(releases []Release) {
	for _, r := range releases {
		if r.Why == WhySpecSeemsWrong {
			if b.wrong == nil {
				b.wrong = map[string]bool{}
			}
			b.wrong[r.SpecHash] = true
		}
	}
}

// newFakes is how many of a card's fakes count as attacks on its spec: they
// ran, no earlier version of the spec was tried with the same change, and
// whoever wrote them runs a model of another family than the spec's writer.
func (b *board) newFakes(c card) int {
	seen := map[string]bool{}
	for _, s := range b.before(b.specs[c.spec]) {
		if cs := b.cards[lastSegment(s.Path)]; len(cs) > 0 {
			for _, f := range cs[0].body.Fakes {
				seen[change(f)] = true
			}
		}
	}
	n := 0
	for _, f := range c.body.Fakes {
		by := slices.IndexFunc(c.body.Assistants, func(a problems.AssistantCheck) bool { return a.Attack == f.Attack })
		if f.Untested || seen[change(f)] || by < 0 || !otherFamily(c.body.Assistants[by]) {
			continue
		}
		seen[change(f)] = true
		n++
	}
	return n
}

// change names what a fake changes, however its patch was written.
func change(f problems.FakeCheck) string { return cmp.Or(f.ChangeID, f.Patch) }

// otherFamily says that a lock assistant's model is of another family than
// the one that wrote the spec, for certain.
func otherFamily(a problems.AssistantCheck) bool {
	return apart(a.Family, a.WriterFamily, a.WriterModel)
}

// apart says that an assistant's model family is another than that of the model
// that wrote a spec, for certain. A person who wrote a spec themselves has no
// model.
func apart(family, writers, model string) bool {
	return family != "" && family != writers && (writers != "" || model == "")
}

// writerUnknown says that the spec's writer runs a model of no known family,
// so nothing can show that an attack on it comes from another.
func (c card) writerUnknown() bool {
	return slices.ContainsFunc(c.body.Assistants, func(a problems.AssistantCheck) bool { return a.WriterModel != "" && a.WriterFamily == "" })
}

// lacks says why the rules don't count the attacks on a card, as the end of
// a sentence.
func (b *board) lacks(c card) string {
	n := "none"
	if k := b.newFakes(c); k > 0 {
		n = fmt.Sprintf("only %d", k)
	}
	return fmt.Sprintf("it takes %d new fakes that run, and %s of its did", MinFakes, n)
}

// notRun lists a card's fakes that didn't run, with why.
func (c card) notRun() string {
	var out []string
	for _, f := range c.body.Fakes {
		if f.Untested {
			out = append(out, fmt.Sprintf("%s (%s: %s)", f.Name, f.Gate, clip(strings.Join(strings.Fields(f.Detail), " "))))
		}
	}
	return strings.Join(out, "; ")
}

// wantsAttack says that a spec nobody has locked waits for an attack: it has
// had none, or the problem's rules count none of those it had. One that they send back
// to its writer doesn't.
func (b *board) wantsAttack(spec dataapi.Doc) bool {
	if b.lockAfter > 0 {
		if say := b.ruling(spec).say; say != "" {
			return say == RulesAttack
		}
	}
	return b.unattacked(spec)
}

// attacksBy are an agent's attacks on a spec.
func (b *board) attacksBy(agent, spec string) []problems.AttackRecord {
	var out []problems.AttackRecord
	for _, a := range b.attacks[spec] {
		if str(a.Data, "assistant") == agent {
			out = append(out, attackOf(a))
		}
	}
	return out
}

// barred says why the problem's rules would make nothing of an assistant's
// next attack on a spec, or "" if they would, or if people lock its specs.
func (b *board) barred(a Assistant, spec string) string {
	switch {
	case b.lockAfter == 0:
	case problems.ModelFamily(a.Model) == "":
		return fmt.Sprintf("this problem's rules only count an attack from a model whose family they know, and yours (%s) names none", cmp.Or(a.Model, "none recorded"))
	case len(b.attacksBy(a.Agent, spec)) >= maxTries:
		return fmt.Sprintf("you attacked it %d times, and too few of your fakes ran", maxTries)
	}
	return ""
}

// LockByRules locks the specs of a problem that its rules lock now, and
// returns how many. A new version doesn't take the place of a locked one
// while somebody works on that, or while its work waits to be checked or
// merged. Replicas may do it at once: a lock's id comes from its card.
func (d *Desk) LockByRules(ctx context.Context, problemID string) (int, error) {
	// This read waits for every write committed before it, so that a task that
	// was just given back is seen to be free.
	docs, err := d.Data.QueryLatest(ctx, query.Query{Collection: "problems"})
	if err != nil {
		return 0, err
	}
	i := slices.IndexFunc(docs, func(doc dataapi.Doc) bool { return lastSegment(doc.Path) == problemID })
	if i < 0 {
		return 0, NoProblem(problemID)
	}
	return d.lockByRules(ctx, problemOf(problemID, docs[i].Data))
}

// LockAll does what LockByRules does for every problem. The desk runs it on
// a timer: a card comes from the checker, which doesn't tell the desk.
func (d *Desk) LockAll(ctx context.Context) (int, error) {
	docs, err := d.Data.Query(ctx, query.Query{Collection: "problems"})
	if err != nil {
		return 0, err
	}
	n := 0
	var errs []error
	for _, doc := range docs {
		p := problemOf(lastSegment(doc.Path), doc.Data)
		locked, err := d.lockByRules(ctx, p)
		if err != nil {
			errs = append(errs, fmt.Errorf("problem %s: %w", p.id, err))
		}
		n += locked
	}
	return n, errors.Join(errs...)
}

func (d *Desk) lockByRules(ctx context.Context, p problem) (int, error) {
	if p.lockAfter == 0 {
		return 0, nil
	}
	b, err := d.board(ctx, p)
	if err != nil {
		return 0, err
	}
	n, err := d.lockAgreed(ctx, p, b)
	errs := []error{err}
	var ready []ruling
	for task, spec := range b.newest {
		if !b.wanted(task) || len(b.locked[lastSegment(spec.Path)]) > 0 {
			continue
		}
		if r := b.ruling(spec); r.say == RulesLock {
			ready = append(ready, r)
		}
	}
	var busy map[string]bool
	if len(ready) > 0 {
		if busy, err = d.busy(ctx, p, b); err != nil {
			return n, errors.Join(append(errs, err)...)
		}
	}
	for _, r := range ready {
		if busy[r.card.task] {
			continue
		}
		if err := d.lockAs(ctx, p, r); err != nil {
			errs = append(errs, fmt.Errorf("lock spec %s: %w", r.card.spec, err))
			continue
		}
		n++
	}
	if n > 0 {
		d.moved(p.id)
	}
	return n, errors.Join(errs...)
}

// lockAs writes the lock that a problem's rules put on a spec.
func (d *Desk) lockAs(ctx context.Context, p problem, r ruling) error {
	c := r.card
	data := map[string]any{"problem": p.id, "task": c.task, "spec": c.spec, "specHash": c.specHash, "attacks": r.round,
		"card": c.id, "cardHash": c.hash, "createdAt": stamp(d.now())}
	if !c.lockable {
		data["accepted"] = anys(c.acceptable)
		data["why"] = fmt.Sprintf("The problem's rules lock a task's tests after %s, whatever still gets past them.", attacksWord(p.lockAfter))
		if r.closes {
			data["why"] = fmt.Sprintf("The problem's rules lock the version of a task's tests that follows %s, whatever still gets past it.", attacksWord(p.lockAfter))
		}
	}
	path := "locks/" + c.id + "-rules"
	res, err := d.Data.Commit(ctx, dataapi.BatchWrite{Op: "create", Path: path, Data: data})
	if at, v := conflict(err); at == path { // another replica was first
		_, err = d.Data.GetAt(ctx, path, v)
		return err
	}
	if err != nil {
		return err
	}
	return d.shows(ctx, path, res)
}
