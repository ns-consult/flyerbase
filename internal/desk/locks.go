package desk

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// AI assisted locking (#344). The checker writes a card for each spec
// version it checks: what the spec check found, the fakes it ran, the
// risk. A locker reads the problem's waiting cards, opens the test files
// of the risky ones, and confirms: low-risk cards together, with one yes.
// Each lock names the card its locker saw, and the rules hold it to that
// card (examples/problems/rules/locks.cedar).

// The states of a card, and of a spec in the lock queue.
const (
	// CardReady is lockable and low risk: it can be confirmed with others.
	CardReady = "ready"
	// CardReadFirst is lockable but not low risk: it is confirmed once each
	// of its test files has been opened.
	CardReadFirst = "read-first"
	// CardBlocked found something that blocks the lock, such as a fake
	// that passes: the spec needs a new version, unless the card's
	// acceptable fakes are all that blocks it and its locker accepts them.
	CardBlocked = "blocked"
	// CardUnchecked is a spec with no card that covers every attack on it:
	// it waits for a lock assistant's attack, then for the checker's card.
	CardUnchecked = "unchecked"
	// CardLocked is a card whose spec has been locked.
	CardLocked = "locked"
	// CardAgainst is a card on tests that an agent brought against a change
	// (#673): it says whether that change fails them. They aren't the task's own
	// unless they get locked, which turns the change down.
	CardAgainst = "against"
	// CardSuperseded is a card on a spec that has a newer version, a card
	// the checker has since written again, or one that misses an attack on
	// its spec, which the checker writes again with every attack. Tests against a
	// change are out of date once those that they add to aren't the task's any more.
	CardSuperseded = "superseded"
)

// ErrBadCard is a card whose body doesn't match its hash, or doesn't say
// what its fields say.
var ErrBadCard = errors.New("the card doesn't hold together")

// QueueCard is a spec waiting for a lock, with its newest card.
type QueueCard struct {
	State string `json:"state"`
	// Card is the card's document id and Hash its hash, which a lock
	// names; both are empty for an unchecked spec.
	Card      string `json:"card,omitempty"`
	Hash      string `json:"hash,omitempty"`
	Task      string `json:"task"`
	TaskTitle string `json:"taskTitle,omitempty"`
	Spec      string `json:"spec"`
	SpecHash  string `json:"specHash"`
	// Against is the hand-in that the spec's tests were brought against, if they
	// were: a lock on them turns it down.
	Against string `json:"against,omitempty"`
	// Writer is the person who wrote the spec or whose agent did, and
	// Agent the agent that drafted it. A house agent's spec has no writer.
	Writer string   `json:"writer,omitempty"`
	Agent  string   `json:"agent,omitempty"`
	Risk   string   `json:"risk,omitempty"`
	Areas  []string `json:"areas,omitempty"`
	// TestFiles are the spec's locked test files as path@sha256: what a
	// lock on a card that isn't low risk must say its locker opened.
	TestFiles []string `json:"testFiles,omitempty"`
	// Blocking and Warnings count the card's findings.
	Blocking int `json:"blocking,omitempty"`
	Warnings int `json:"warnings,omitempty"`
	// Acceptable are the fakes that passed every gate, on a card that they
	// alone block: a locker can lock the spec all the same by accepting the
	// patch of each.
	Acceptable []PassingFake `json:"acceptable,omitempty"`
	// Summary is the card on one screen.
	Summary string `json:"summary,omitempty"`
	// Since is when the card was written, or for an unchecked spec when
	// the spec was.
	Since time.Time `json:"since,omitzero"`
	// Yours says the caller wrote the spec, or their agent did, so someone
	// else locks it.
	Yours bool `json:"yours,omitempty"`
	// Attacks is how many lock assistants have attacked the spec: an
	// unchecked spec with none waits for one, and one with some waits for
	// the checker.
	Attacks int `json:"attacks,omitempty"`
	// Earlier are the fakes that got past the must-pass tests of the task's
	// earlier specs, newest spec first, and what the card says of each.
	Earlier []EarlierFake `json:"earlier,omitempty"`
	// Rules says what the problem's rules make of the card, where they lock
	// its specs: RulesLock, RulesAttack or RulesRewrite, or "" while they
	// leave it alone because somebody works on the task. Round is how many of
	// the attacks after which they lock the task's tests it has had.
	Rules string `json:"rules,omitempty"`
	Round int    `json:"round,omitempty"`
	// Closes says that nobody attacks the spec, since it follows the last attack on
	// its task's tests: an unchecked one waits for the checker as it is.
	Closes bool `json:"closes,omitempty"`
}

// PassingFake is a fake that passed every gate.
type PassingFake struct {
	Name string `json:"name"`
	// Attack is the attack it came from, if a lock assistant wrote it.
	Attack string `json:"attack,omitempty"`
	// Patch is the sha256 of its patch: what a confirmation accepts.
	Patch string `json:"patch"`
}

// What a card says of a fake that got past an earlier version of its spec.
const (
	// EarlierCaught: the spec's own tests catch it now.
	EarlierCaught = "caught"
	// EarlierPasses: it gets past them again.
	EarlierPasses = "passes"
	// EarlierUntested: the check didn't run it, or no test had a say, as
	// when its patch no longer applies.
	EarlierUntested = "untested"
)

// EarlierFake is a fake that got past the must-pass tests of an earlier
// version of a spec.
type EarlierFake struct {
	Name string `json:"name"`
	// Spec is the newest version it got past.
	Spec string `json:"spec"`
	Now  string `json:"now"`
}

// Queue is a problem's lock queue: each open task whose newest spec has
// no lock, with that spec's newest card. Cards that can be confirmed
// together come first, then the ones to read first, then the blocked and
// the unchecked, oldest first within each.
type Queue struct {
	Problem string `json:"problem"`
	// LockAfterAttacks is set where the problem's rules lock its specs: once
	// an attack finds nothing that gets past a spec's tests, or after that
	// many attacks at most. A person can still lock one before that. CloseGaps
	// says that tests which something got past in the last of them are written once
	// more, and that version is locked without another attack.
	LockAfterAttacks int         `json:"lockAfterAttacks,omitempty"`
	CloseGaps        bool        `json:"closeGaps,omitempty"`
	Cards            []QueueCard `json:"cards"`
	// Checking is what the checker is on right now, as the live feed has it:
	// the card of an unchecked spec, or a hand-in. Checks are all that it is on.
	Checking *Checking  `json:"checking,omitempty"`
	Checks   []Checking `json:"checks,omitempty"`
	// YourLocks is the caller's record as a locker: how many of the
	// problem's specs they locked, and how many of those let a wrong
	// hand-in through. Nobody else's is given.
	YourLocks *Record `json:"yourLocks,omitempty"`
}

// CardView is one card in full, with the test files a locker opens.
type CardView struct {
	QueueCard
	// Wants is what the spec's task is for, in the words of whoever asked for
	// it, if it was asked for before it had tests.
	Wants string        `json:"wants,omitempty"`
	Body  problems.Card `json:"body"`
	Files []CardFile    `json:"files"`
	// Objection is what the agent said that brought the tests against a change, if
	// one did, with what the checker and a second agent make of them.
	Objection *Reading `json:"objection,omitempty"`
	// FakePatches are the lock assistants' fakes that got past the spec's
	// must-pass tests, in full: what a new version of the spec has to
	// catch. A reader who may not read an attack gets none from it.
	FakePatches []FakePatch `json:"fakePatches,omitempty"`
	// Records are the records on this problem of the lock assistants that
	// attacked the spec, for its owner and lockers, who decide on it.
	Records []AssistantRecord `json:"records,omitempty"`
}

// CardFile is one of a card's locked test files, as the spec holds it.
type CardFile struct {
	// Path is where the checker puts the file, Source where the spec
	// keeps it, and SHA256 its pinned hash.
	Path   string `json:"path"`
	Source string `json:"source"`
	SHA256 string `json:"sha256"`
	// Opened is what to send back, among a confirmation's opened files,
	// once the file has been read: path@sha256.
	Opened  string `json:"opened"`
	Content string `json:"content"`
}

// FakePatch is a fake a lock assistant wrote, which got past a spec's
// must-pass tests.
type FakePatch struct {
	Name string `json:"name"`
	// Attack is the attack it came from, and Kind how it games the tests.
	Attack string `json:"attack"`
	Kind   string `json:"kind"`
	// Wrong is what is wrong with it, if whoever wrote it said so.
	Wrong string `json:"wrong,omitempty"`
	// Gate is the gate that refused it after all: keep-passing, or rerun if
	// the tests caught it only the second time. It is empty for a fake that
	// passed every gate.
	Gate string `json:"gate,omitempty"`
	// Base is the commit that the checker tried it on, if its patch no longer applies
	// to the branch that the spec's hand-ins are checked on.
	Base string `json:"base,omitempty"`
	// Patch is the fake, as a git diff against the spec's base, and SHA256
	// its hash: what a locker who accepts the fake names.
	Patch  string `json:"patch"`
	SHA256 string `json:"sha256"`
}

// Confirmation is a locker's yes to one card.
type Confirmation struct {
	Card string `json:"card"`
	// CardHash is the hash of the card as the locker read it.
	CardHash string `json:"cardHash"`
	// Opened lists the test files the locker opened, as path@sha256. A
	// card that isn't low risk needs every one of its test files, and so
	// does a blocked one.
	Opened []string `json:"opened,omitempty"`
	// Accepted names, by the sha256 of its patch, each of a blocked card's
	// acceptable fakes, and Why says why they are no reason to wait for a
	// new version of the spec. No other card takes them.
	Accepted []string `json:"accepted,omitempty"`
	Why      string   `json:"why,omitempty"`
}

// Confirmed is what a confirmation wrote.
type Confirmed struct {
	// Locks are the new locks; Already the cards the caller had locked.
	Locks   []string `json:"locks"`
	Already []string `json:"already,omitempty"`
	// TurnedDown are the changes that fail tests which were brought against them
	// and are locked now.
	TurnedDown []TurnedDown `json:"turnedDown,omitempty"`
}

// CardDoc is the document the checker writes for a spec check's card on
// spec, as cards/{spec}-{the first 16 of its hash}. Its body is the card
// as JSON, and its other fields repeat what the rules need.
func CardDoc(c problems.Card, spec string, now time.Time) (string, map[string]any, error) {
	body, err := json.Marshal(c)
	if err != nil {
		return "", nil, err
	}
	sum := sha256.Sum256(body)
	hash := hex.EncodeToString(sum[:])
	files := make([]any, len(c.Spec.Tests))
	for i, f := range c.Spec.Tests {
		files[i] = f.Path + "@" + f.SHA256
	}
	areas := make([]any, len(c.Risk.Areas))
	for i, a := range c.Risk.Areas {
		areas[i] = a
	}
	doc := map[string]any{
		"problem": c.Problem, "task": c.Task, "spec": spec, "specHash": c.Spec.SHA256,
		"lockable": c.Lockable, "risk": c.Risk.Level, "areas": areas, "testFiles": files,
		"hash": hash, "summary": c.Summary(), "body": string(body), "createdAt": stamp(now),
	}
	if ps := patches(c); len(ps) > 0 {
		doc["acceptable"] = anys(ps)
	}
	return "cards/" + spec + "-" + hash[:16], doc, nil
}

// patches are the hashes of the fakes a locker of a card may accept. Two
// lock assistants can write the same one. There are none on a card that leaves out what
// the packages' other tests do: nobody may lock by what it says.
func patches(c problems.Card) []string {
	if c.Others == problems.OthersNever {
		return nil
	}
	var out []string
	for _, f := range c.Acceptable() {
		out = append(out, f.Patch)
	}
	return out
}

// card is a card document, checked against itself.
type card struct {
	id, problem, task, spec, specHash, hash string
	risk                                    string
	lockable                                bool
	testFiles                               []string
	// acceptable are the patches the rules let a locker accept. A card from
	// before they were on cards has none, whatever its body says.
	acceptable []string
	body       problems.Card
	at         time.Time
	version    uint64
}

func cardOf(doc dataapi.Doc) (card, error) {
	d := doc.Data
	c := card{id: lastSegment(doc.Path), problem: str(d, "problem"), task: str(d, "task"), spec: str(d, "spec"),
		specHash: str(d, "specHash"), hash: str(d, "hash"), risk: str(d, "risk"), testFiles: strs(d, "testFiles"),
		acceptable: strs(d, "acceptable"), at: bornAt(doc), version: doc.Version}
	c.lockable, _ = d["lockable"].(bool)
	body := str(d, "body")
	sum := sha256.Sum256([]byte(body))
	if hex.EncodeToString(sum[:]) != c.hash {
		return c, fmt.Errorf("%w: card %s's body doesn't match its hash", ErrBadCard, c.id)
	}
	if err := json.Unmarshal([]byte(body), &c.body); err != nil {
		return c, fmt.Errorf("%w: card %s: %w", ErrBadCard, c.id, err)
	}
	var files []string
	for _, f := range c.body.Spec.Tests {
		files = append(files, f.Path+"@"+f.SHA256)
	}
	b := c.body
	if b.Problem != c.problem || b.Task != c.task || b.Spec.SHA256 != c.specHash || b.Lockable != c.lockable ||
		b.Risk.Level != c.risk || !sameSet(files, c.testFiles) || len(c.acceptable) > 0 && !sameSet(patches(b), c.acceptable) {
		return c, fmt.Errorf("%w: card %s's fields don't say what its body says", ErrBadCard, c.id)
	}
	return c, nil
}

func sameSet(a, b []string) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(slices.Compact(a), slices.Compact(b))
}

// bornAt is when the log saw a document created, else when the document
// says it was. The log's time comes first: a writer picks its own
// createdAt, and a spec dated far ahead would otherwise stay the newest
// version of its task for good.
func bornAt(doc dataapi.Doc) time.Time {
	if doc.CreateTime != nil {
		return *doc.CreateTime
	}
	return timeOf(doc.Data, "createdAt")
}

// newer orders two documents by when they were created, then by version.
func newer(at time.Time, v uint64, thanAt time.Time, thanV uint64) bool {
	if !at.Equal(thanAt) {
		return at.After(thanAt)
	}
	return v > thanV
}

// passing are the fakes a locker of the card may accept.
func (c card) passing() []PassingFake {
	if len(c.acceptable) == 0 {
		return nil
	}
	var out []PassingFake
	for _, f := range c.body.Acceptable() {
		out = append(out, PassingFake{Name: f.Name, Attack: f.Attack, Patch: f.Patch})
	}
	return out
}

// cardNamed is the card with this id, whichever of the problem's specs it is on.
func (b *board) cardNamed(id string) (card, bool) {
	for _, cs := range b.cards {
		for _, c := range cs {
			if c.id == id {
				return c, true
			}
		}
	}
	return card{}, false
}

// state says where a card stands.
func (c card) state() string {
	switch {
	case !c.lockable:
		return CardBlocked
	case c.risk == problems.RiskLow:
		return CardReady
	}
	return CardReadFirst
}

func (c card) entry(spec dataapi.Doc, taskTitle, person string) QueueCard {
	q := QueueCard{State: c.state(), Card: c.id, Hash: c.hash, Task: c.task, TaskTitle: taskTitle, Spec: c.spec,
		SpecHash: c.specHash, Against: str(spec.Data, "against"), Writer: str(spec.Data, "writer"), Agent: str(spec.Data, "agent"),
		Risk: c.risk, Areas: c.body.Risk.Areas, TestFiles: c.testFiles, Summary: c.body.Summary(), Since: c.at}
	for _, f := range c.body.Findings {
		if f.Blocks {
			q.Blocking++
		} else {
			q.Warnings++
		}
	}
	q.Acceptable = c.passing()
	q.Yours = person != "" && q.Writer == person
	return q
}

// board is what the desk knows of a problem's specs, cards and locks.
type board struct {
	tree
	newest  map[string]dataapi.Doc   // task -> its newest spec, of those that aren't aside
	specs   map[string]dataapi.Doc   // spec id -> spec
	cards   map[string][]card        // spec id -> its cards, newest first
	locked  map[string][]string      // spec id -> who locked it, "" for the problem's rules
	attacks map[string][]dataapi.Doc // spec id -> the lock assistants' attacks on it
	locks   []dataapi.Doc            // the locks themselves
	bad     []error                  // cards that don't hold together
	joinURL string                   // the desk's join.txt
	owner   string                   // who opened the problem
	owners  []string                 // its other owners
	// lockAfter is the most attacks on a task's tests before the problem's
	// rules lock them, or 0 where only people do, and closeGaps says that the
	// version after that one closes what it found.
	lockAfter int
	closeGaps bool
	// wrong are the versions of tasks' tests that agents gave back as wrong, by
	// their hash. It is only filled in where the rules need it: on a problem where
	// a new version waits to take the place of a locked one.
	wrong map[string]bool
	// admitted are the yeses of the problem's owner to members' changes on that
	// branch, by the hand-in's id, if those wait for one.
	admitted map[string]*Approved
	// branch is what the problem's branch holds, if it has one.
	branch *Branch
	// attackers are the agents on a spec's tests right now, by its id, and next
	// those that may get some to attack by themselves, once they are through with what
	// they do now. writers are those that write tests or wait for some to write, and
	// those that wrote some for the problem and were at the desk a while ago. Only the
	// status feed fills them in.
	attackers map[string][]presence
	next      []Assistant
	writers   []seat
	// readers are the agents that read a change right now, and readings what
	// agents found in one, both by its hand-in's id. judges are those that judge
	// tests which came with one, by the version that has them. Only the status
	// feed fills them in.
	readers  map[string][]presence
	readings map[string][]Reading
	judges   map[string][]presence
	// notes are what stands on the problem's board, newest first, with every
	// question that is open. Only the status feed fills them in.
	notes []Note
	// decided are who said yes or no to making an item in parts, by the release that
	// names those, and splitters the agents that have such parts to judge, by the item.
	// Only the status feed fills them in.
	decided   map[string]*Decision
	splitters map[string][]presence
	// approved are the changes that the problem's owner has approved for a
	// release, and takenBack those that the main branch had and took back, by their
	// hand-ins. Only the status feed fills them in.
	approved  map[string]*Approved
	takenBack map[string]*TakenBack
	// answers are what was said about the demos of changes, by their hand-ins' ids, and
	// notMeant those that sent one back, by the hash of the tests that it had passed.
	answers, notMeant map[string]*DemoAnswer
}

// board lists a problem's tasks, specs, cards, locks and attacks with the
// desk's own credentials, once the caller has read the problem: their
// rules look at the problem, and a rule that looks at another document
// can't filter a query.
func (d *Desk) board(ctx context.Context, p problem) (*board, error) {
	b := &board{newest: map[string]dataapi.Doc{}, specs: map[string]dataapi.Doc{},
		cards: map[string][]card{}, locked: map[string][]string{}, attacks: map[string][]dataapi.Doc{}, joinURL: d.JoinURL, owner: p.owner, owners: p.owners, lockAfter: p.lockAfter, closeGaps: p.closeGaps}
	tasks, err := d.byProblem(ctx, "tasks", p.id)
	if err != nil {
		return nil, err
	}
	b.tree = treeOf(tasks)
	specs, err := d.byProblem(ctx, "specs", p.id)
	if err != nil {
		return nil, err
	}
	for _, s := range specs {
		b.specs[lastSegment(s.Path)] = s
	}
	cards, err := d.byProblem(ctx, "cards", p.id)
	if err != nil {
		return nil, err
	}
	for _, doc := range cards {
		c, err := cardOf(doc)
		if err != nil {
			b.bad = append(b.bad, err)
			continue
		}
		b.cards[c.spec] = append(b.cards[c.spec], c)
	}
	for spec := range b.cards {
		slices.SortFunc(b.cards[spec], func(x, y card) int {
			if newer(x.at, x.version, y.at, y.version) {
				return -1
			}
			return 1
		})
	}
	locks, err := d.byProblem(ctx, "locks", p.id)
	if err != nil {
		return nil, err
	}
	b.locks = locks
	for _, l := range locks {
		b.locked[str(l.Data, "spec")] = append(b.locked[str(l.Data, "spec")], str(l.Data, "by"))
	}
	for _, s := range specs {
		task := str(s.Data, "task")
		if cur, ok := b.newest[task]; !b.aside(s) && (!ok || newer(bornAt(s), s.Version, bornAt(cur), cur.Version)) {
			b.newest[task] = s
		}
	}
	attacks, err := d.byProblem(ctx, "attacks", p.id)
	if err != nil {
		return nil, err
	}
	for _, a := range attacks {
		b.attacks[str(a.Data, "spec")] = append(b.attacks[str(a.Data, "spec")], a)
	}
	if b.branch, err = d.onBranch(ctx, p); err != nil {
		return nil, err
	}
	if b.lockAfter > 0 && b.anyReplaces() {
		releases, err := d.releases(ctx, p.id)
		if err != nil {
			return nil, err
		}
		b.calledWrong(releases)
	}
	return b, nil
}

// aside says that a spec was written against a change and that nobody has locked
// it. The checker tries it on that change, and otherwise it isn't one of its
// task's versions: nobody attacks it, and no hand-in is checked against it.
func (b *board) aside(spec dataapi.Doc) bool {
	return str(spec.Data, "against") != "" && len(b.locked[lastSegment(spec.Path)]) == 0
}

// stateOf says where a card stands now: locked, superseded or its own state.
func (b *board) stateOf(c card) string {
	switch {
	case len(b.locked[c.spec]) > 0:
		return CardLocked
	case !b.current(c), b.misses(c) != "":
		return CardSuperseded
	case b.aside(b.specs[c.spec]):
		return CardAgainst
	}
	return c.state()
}

// current says c is the newest card on its task's newest spec, or on one against a
// change that adds to the task's locked tests as they are now.
func (b *board) current(c card) bool {
	if cs := b.cards[c.spec]; len(cs) > 0 && cs[0].id != c.id {
		return false
	}
	if spec := b.specs[c.spec]; b.aside(spec) {
		return str(spec.Data, "adds") == str(newestLocks(b.locks)[c.task].Data, "spec")
	}
	return lastSegment(b.newest[c.task].Path) == c.spec
}

// before lists the versions of a spec's task that are older than it, newest first,
// without those that are aside.
func (b *board) before(spec dataapi.Doc) []dataapi.Doc {
	var out []dataapi.Doc
	for _, s := range b.specs {
		if str(s.Data, "task") == str(spec.Data, "task") && !b.aside(s) && newer(bornAt(spec), spec.Version, bornAt(s), s.Version) {
			out = append(out, s)
		}
	}
	slices.SortFunc(out, func(x, y dataapi.Doc) int {
		if newer(bornAt(x), x.Version, bornAt(y), y.Version) {
			return -1
		}
		return 1
	})
	return out
}

// gotPast says a fake got past its spec's must-pass tests, at least once: it
// passed every gate, or only tests outside mustPass caught it, or only a
// second run did.
func gotPast(f problems.FakeCheck) bool {
	return !f.Untested && (!f.Caught || f.Gate == problems.GateKeepPassing)
}

// becameOf is what a spec's tests make of each fake that its card c ran, by the
// fake's patch, and of those that it needn't run (stillCaught).
func (b *board) becameOf(c card) map[string]string {
	now := b.stillCaught(b.specs[c.spec])
	for _, f := range c.body.Fakes {
		switch {
		case f.Untested:
			now[f.Patch] = EarlierUntested
		case gotPast(f):
			now[f.Patch] = EarlierPasses
		default:
			now[f.Patch] = EarlierCaught
		}
	}
	return now
}

// stillCaught has EarlierCaught for each fake, by its patch, that a version of a
// task's tests catches which the spec only adds to, if it does: that one's tests are
// all in the spec, as they were.
func (b *board) stillCaught(spec dataapi.Doc) map[string]string {
	caught := map[string]string{}
	if cs := b.cards[str(spec.Data, "adds")]; len(cs) > 0 {
		caught = b.becameOf(cs[0])
		maps.DeleteFunc(caught, func(_, now string) bool { return now != EarlierCaught })
	}
	return caught
}

// earlierFakes are the fakes that got past the versions of a spec before
// c's, as their newest cards say, and what c says of each. The same patch is
// the same fake, whatever its name.
func (b *board) earlierFakes(c card) []EarlierFake {
	now := b.becameOf(c)
	var out []EarlierFake
	seen := map[string]bool{}
	for _, s := range b.before(b.specs[c.spec]) {
		id := lastSegment(s.Path)
		if len(b.cards[id]) == 0 {
			continue
		}
		for _, f := range b.cards[id][0].body.Fakes {
			if gotPast(f) && !seen[f.Patch] {
				seen[f.Patch] = true
				out = append(out, EarlierFake{Name: f.Name, Spec: id, Now: firstNonEmpty(now[f.Patch], EarlierUntested)})
			}
		}
	}
	return out
}

// uncovered lists the attacks on a spec that card c didn't run, each
// as its attack document: all of them when c is nil. A card covers an
// attack when one of its assistants is that attack, at its hash.
func (b *board) uncovered(spec string, c *card) []dataapi.Doc {
	var out []dataapi.Doc
	for _, a := range b.attacks[spec] {
		id, hash := lastSegment(a.Path), str(a.Data, "hash")
		if c == nil || !slices.ContainsFunc(c.body.Assistants, func(x problems.AssistantCheck) bool { return x.Attack == id && x.Hash == hash }) {
			out = append(out, a)
		}
	}
	return out
}

// misses says what a card lacks to be complete, as in "an attack on spec s1",
// or "" if it lacks nothing. A card that misses something is as good as none:
// it could hide what that would show, so the checker writes the spec another.
// One from before cards listed the fakes a locker may accept misses the list.
func (b *board) misses(c card) string {
	if n := len(b.uncovered(c.spec, &c)); n > 0 {
		return attacksWord(n) + " on spec " + c.spec
	}
	for _, f := range b.toRun(b.specs[c.spec]) {
		if !slices.ContainsFunc(c.body.Fakes, func(x problems.FakeCheck) bool { return x.Patch == f.SHA256 }) {
			return fmt.Sprintf("fake %s of an attack on an earlier version of spec %s", f.Name, c.spec)
		}
	}
	if len(c.acceptable) == 0 && len(patches(c.body)) > 0 {
		return "the list of fakes that a locker may accept"
	}
	if c.body.Against == nil && b.aside(b.specs[c.spec]) {
		return "what the change does that its tests were brought against"
	}
	return ""
}

// CardWait is a spec waiting for the checker's card: the newest spec of an
// open task, with no lock, that lock assistants have attacked, and whose
// newest card, if it has one, misses something. Attacks are every attack on
// it, by id, and Earlier the fakes that its card has to run besides theirs,
// since an earlier version of it let them through. One that nobody attacks,
// since it follows the last attack on its task's tests, waits without one, and
// has to run those that an earlier version caught too.
//
// A spec that an agent brought against a change waits for its card without an
// attack, for as long as that change counts and no release has taken it. The
// card then says whether the change fails its tests.
type CardWait struct {
	Spec    dataapi.Doc
	Attacks []problems.AttackRecord
	Earlier []problems.Fake
	Against *Against
	// OneIsEnough says that the problem's rules send the spec back to its writer once one of
	// these fakes gets past all tests, whatever the others do.
	OneIsEnough bool
}

// Against is the change that a spec was written against: a hand-in, whose commits
// up to Head the checker passed on top of Base.
type Against struct {
	Handin, Base, Head string
}

// WaitingForCards lists a problem's specs that wait for the checker's
// card, oldest first. It reads with the desk's Data credentials, so the
// checker asks it with its own.
func (d *Desk) WaitingForCards(ctx context.Context, problemID string) ([]CardWait, error) {
	// Nothing waits on a problem that nobody has opened yet. Its tasks are looked
	// for all the same: a Data API at a wrong address doesn't have it either, and
	// that is an error only where something is listed.
	p := problem{id: problemID}
	switch doc, err := d.Data.Get(ctx, "problems/"+problemID); {
	case err == nil:
		p = problemOf(problemID, doc.Data)
	case status(err) != http.StatusNotFound:
		return nil, err
	}
	b, err := d.board(ctx, p)
	if err != nil {
		return nil, err
	}
	var out []CardWait
	for task, spec := range b.newest {
		id := lastSegment(spec.Path)
		if !b.wanted(task) || len(b.locked[id]) > 0 {
			continue
		}
		if cs := b.cards[id]; len(cs) == 0 && b.unattacked(spec) || len(cs) > 0 && b.misses(cs[0]) == "" {
			continue // no attack yet, or its card has everything on it
		}
		out = append(out, b.cardWait(spec))
	}
	against, err := d.againstChanges(ctx, b, problemID)
	if err != nil {
		return nil, err
	}
	out = append(out, against...)
	slices.SortFunc(out, func(x, y CardWait) int {
		return cmp.Or(bornAt(x.Spec).Compare(bornAt(y.Spec)), strings.Compare(x.Spec.Path, y.Spec.Path))
	})
	return out, nil
}

// cardWait is a spec that waits for its card, with what that has to run.
func (b *board) cardWait(spec dataapi.Doc) CardWait {
	w := CardWait{Spec: spec}
	tried := map[string]bool{} // by an attack on this version
	for _, a := range b.attacks[lastSegment(spec.Path)] {
		w.Attacks = append(w.Attacks, attackOf(a))
		fakes, _ := b.fakesOf(lastSegment(a.Path))
		for _, f := range fakes {
			tried[patchHash(f)] = true
		}
	}
	for _, f := range b.toRun(spec) {
		if !tried[f.SHA256] {
			w.Earlier = append(w.Earlier, problems.Fake{Name: f.Name, Patch: []byte(f.Patch), Attack: f.Attack})
		}
	}
	slices.SortFunc(w.Attacks, func(x, y problems.AttackRecord) int { return strings.Compare(x.ID, y.ID) })
	w.OneIsEnough = b.oneIsEnough(spec)
	return w
}

// againstChanges are the specs on a problem's board that agents brought against a
// change and that wait for the checker to try them on it.
func (d *Desk) againstChanges(ctx context.Context, b *board, problemID string) ([]CardWait, error) {
	var wait []dataapi.Doc
	for id, spec := range b.specs {
		if cs := b.cards[id]; b.aside(spec) && (len(cs) == 0 || b.misses(cs[0]) != "") {
			wait = append(wait, spec)
		}
	}
	if len(wait) == 0 {
		return nil, nil
	}
	branch, err := d.CollectsOn(ctx, problemID)
	if err != nil {
		return nil, err
	}
	passed, err := d.passed(ctx, problemID, func(t dataapi.Doc, newest bool) bool {
		return newest && (str(t.Data, "status") == "open" || awaitsRelease(t, branch))
	})
	if err != nil {
		return nil, err
	}
	var out []CardWait
	for _, spec := range wait {
		i := slices.IndexFunc(passed, func(p Passed) bool {
			return p.Rejected == nil && lastSegment(p.Handin.Path) == str(spec.Data, "against")
		})
		if i < 0 {
			continue
		}
		w := b.cardWait(spec)
		w.Against = &Against{Handin: lastSegment(passed[i].Handin.Path)}
		w.Against.Base, w.Against.Head = passedCommits(str(passed[i].Verdict.Data, "body"))
		out = append(out, w)
	}
	return out, nil
}

// Locks is a problem's lock queue, for the caller whose credentials as
// carries; person is the person among them, if any, so the queue can say
// which specs are theirs. Whoever reads the problem reads its queue.
func (d *Desk) Locks(ctx context.Context, as Client, person, problemID string) (Queue, error) {
	pd, err := as.Get(ctx, "problems/"+problemID)
	if err != nil {
		return Queue{}, err
	}
	p := problemOf(problemID, pd.Data)
	b, err := d.board(ctx, p)
	if err != nil {
		return Queue{}, err
	}
	busy, err := d.busy(ctx, p, b)
	if err != nil {
		return Queue{}, err
	}
	q := Queue{Problem: problemID, LockAfterAttacks: b.lockAfter, CloseGaps: b.closeGaps, Cards: []QueueCard{}}
	for task, spec := range b.newest {
		t := b.tasks[task]
		if !b.wanted(task) {
			continue
		}
		id := lastSegment(spec.Path)
		if len(b.locked[id]) > 0 {
			continue // on the desk
		}
		if cs := b.cards[id]; len(cs) > 0 && b.misses(cs[0]) == "" {
			e := cs[0].entry(spec, str(t.Data, "title"), person)
			e.Attacks, e.Earlier, e.Closes = len(b.attacks[id]), b.earlierFakes(cs[0]), b.closes(spec)
			e.Rules, e.Round = b.says(spec, busy[task])
			q.Cards = append(q.Cards, e)
			continue
		}
		q.Cards = append(q.Cards, QueueCard{State: CardUnchecked, Task: task, TaskTitle: str(t.Data, "title"), Spec: id,
			SpecHash: str(spec.Data, "hash"), Writer: str(spec.Data, "writer"), Agent: str(spec.Data, "agent"),
			Yours: person != "" && str(spec.Data, "writer") == person, Since: bornAt(spec), Attacks: len(b.attacks[id]), Closes: b.closes(spec)})
	}
	order := map[string]int{CardReady: 0, CardReadFirst: 1, CardBlocked: 2, CardUnchecked: 3}
	slices.SortFunc(q.Cards, func(x, y QueueCard) int {
		return cmp.Or(cmp.Compare(order[x.State], order[y.State]), x.Since.Compare(y.Since), strings.Compare(x.Task, y.Task))
	})
	if q.YourLocks, err = d.lockerRecord(ctx, b, person, problemID); err != nil {
		return Queue{}, err
	}
	f, err := d.Feed(ctx, problemID)
	if err != nil {
		return Queue{}, err
	}
	q.Checking, q.Checks = f.Checking, ChecksOf(f.Checking, f.Checks)
	return q, nil
}

// Card reads one card in full for the caller whose credentials as carries,
// with its spec's locked test files, each checked against the hash the
// spec pins: what a locker opens before confirming a card that isn't low
// risk.
func (d *Desk) Card(ctx context.Context, as Client, person, id string) (CardView, error) {
	doc, err := as.Get(ctx, "cards/"+id)
	if err != nil {
		return CardView{}, err
	}
	c, err := cardOf(doc)
	if err != nil {
		return CardView{}, err
	}
	spec, err := as.Get(ctx, "specs/"+c.spec)
	if err != nil {
		return CardView{}, err
	}
	p, err := d.problem(ctx, c.problem)
	if err != nil {
		return CardView{}, err
	}
	b, err := d.board(ctx, p)
	if err != nil {
		return CardView{}, err
	}
	v := CardView{QueueCard: c.entry(spec, str(b.tasks[c.task].Data, "title"), person), Wants: str(b.tasks[c.task].Data, "wants"), Body: c.body}
	v.State, v.Earlier = b.stateOf(c), b.earlierFakes(c)
	if v.State == CardAgainst && p.owns(person) {
		v.Yours = false // whose agent only added to tests that were locked before
	}
	if v.Against != "" {
		readings, err := d.readings(ctx, b, c.problem)
		if err != nil {
			return CardView{}, err
		}
		for _, r := range readings[v.Against] {
			if specOf(r) == c.spec {
				v.Objection = &r
			}
		}
	}
	if v.State == c.state() && b.wanted(c.task) {
		busy, err := d.busy(ctx, p, b)
		if err != nil {
			return CardView{}, err
		}
		v.Rules, v.Round = b.says(b.specs[c.spec], busy[c.task])
	}
	loaded, err := problems.Parse(SpecFile, []byte(str(spec.Data, "body")))
	if err != nil {
		return CardView{}, fmt.Errorf("%w: %w", ErrBadSpec, err)
	}
	files, _ := spec.Data["files"].(map[string]any)
	for _, f := range loaded.Spec.Tests.Files {
		content, _ := files[f.Source].(string)
		sum := sha256.Sum256([]byte(content))
		if _, ok := files[f.Source]; !ok || hex.EncodeToString(sum[:]) != f.SHA256 {
			return CardView{}, fmt.Errorf("%w: spec %s: locked test %s is missing or doesn't match its pinned hash", ErrBadSpec, c.spec, f.Source)
		}
		v.Files = append(v.Files, CardFile{Path: f.Path, Source: f.Source, SHA256: f.SHA256, Opened: f.Path + "@" + f.SHA256, Content: content})
	}
	past := slices.DeleteFunc(slices.Clone(c.body.Fakes), func(f problems.FakeCheck) bool { return !gotPast(f) })
	if v.FakePatches, err = fakePatches(past, readingAs(ctx, as)); err != nil {
		return CardView{}, err
	}
	if p.decides(person) {
		if v.Records, err = d.assistantRecords(ctx, b, c.body.Assistants, c.problem); err != nil {
			return CardView{}, err
		}
	}
	return v, nil
}

// readAttack reads an attack's fakes, by its id: none, if they may not be read.
type readAttack func(id string) ([]problems.AttackFake, error)

// fakePatches reads the patches of fakes that the checker ran from the attacks
// they came from. Each has to be the one that it ran.
func fakePatches(checked []problems.FakeCheck, read readAttack) ([]FakePatch, error) {
	var out []FakePatch
	for _, f := range checked {
		if f.Attack == "" {
			continue
		}
		fakes, err := read(f.Attack)
		if err != nil {
			return nil, err
		}
		for _, a := range fakes {
			if a.Name == f.Name && patchHash(a) == f.Patch {
				out = append(out, FakePatch{Name: a.Name, Attack: f.Attack, Kind: a.Kind, Wrong: a.Wrong, Gate: f.Gate, Base: f.Base, Patch: a.Patch, SHA256: f.Patch})
			}
		}
	}
	return out, nil
}

// patchHash is what a card calls a fake's patch.
func patchHash(f problems.AttackFake) string {
	sum := sha256.Sum256([]byte(f.Patch))
	return hex.EncodeToString(sum[:])
}

// readingAs reads attacks with the caller's credentials, each once. One they
// may not read gives no fakes.
func readingAs(ctx context.Context, as Client) readAttack {
	type answer struct {
		fakes []problems.AttackFake
		err   error
	}
	read := map[string]answer{}
	return func(id string) ([]problems.AttackFake, error) {
		a, ok := read[id]
		if !ok {
			a.fakes, a.err = attackFakes(ctx, as, id)
			read[id] = a
		}
		return a.fakes, a.err
	}
}

func attackFakes(ctx context.Context, as Client, id string) ([]problems.AttackFake, error) {
	doc, err := as.Get(ctx, "attacks/"+id)
	if s := status(err); s == 403 || s == 404 {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	atk, err := attackOf(doc).Open()
	if err != nil {
		return nil, err
	}
	return atk.Fakes, nil
}

// fakesOf reads an attack's fakes from what the board lists.
func (b *board) fakesOf(id string) ([]problems.AttackFake, error) {
	for _, attacks := range b.attacks {
		for _, a := range attacks {
			if lastSegment(a.Path) != id {
				continue
			}
			atk, err := attackOf(a).Open()
			if err != nil {
				return nil, err
			}
			return atk.Fakes, nil
		}
	}
	return nil, nil
}

// Confirm locks the specs of the cards a person confirms, as that person,
// whose credentials as carries, so the rules check that they are one of
// the problem's lockers and didn't write the spec. All the locks are
// written together, or none is. Each card must be the newest on the
// newest spec of its task, find nothing that blocks a lock but fakes that
// the person accepts, and match the hash the person read; a card that isn't
// low risk, or that has fakes to accept, needs each of its test files
// opened. A card the person had already locked is reported, not locked
// again.
//
// Tests that an agent brought against a change have a card too. To lock them
// turns that change down, for the objection that they came with, and puts its
// task back on the desk.
func (d *Desk) Confirm(ctx context.Context, as Client, person, problemID string, cs []Confirmation, note string) (Confirmed, error) {
	if person == "" {
		return Confirmed{}, fmt.Errorf("%w: locking is a person's act; sign in as yourself, not as an agent", ErrNotAllowed)
	}
	if len(cs) == 0 {
		return Confirmed{}, errors.New("confirm at least one card")
	}
	b, err := d.board(ctx, problem{id: problemID}) // a person's lock goes by the card alone
	if err != nil {
		return Confirmed{}, err
	}
	out := Confirmed{Locks: []string{}}
	var writes []dataapi.BatchWrite
	var against []card
	seen, cards := map[string]bool{}, map[string]string{} // cards are those to lock, by their tasks
	for _, cf := range cs {
		if seen[cf.Card] {
			continue
		}
		seen[cf.Card] = true
		doc, err := as.Get(ctx, "cards/"+cf.Card)
		if err != nil {
			return Confirmed{}, fmt.Errorf("card %s: %w", cf.Card, err)
		}
		c, err := cardOf(doc)
		if err != nil {
			return Confirmed{}, err
		}
		if c.problem != problemID {
			return Confirmed{}, fmt.Errorf("card %s is for problem %s, not %s", c.id, c.problem, problemID)
		}
		if cf.CardHash != c.hash {
			return Confirmed{}, fmt.Errorf("card %s's hash is %s, not the %q sent: read the card again", c.id, short(c.hash), cf.CardHash)
		}
		if slices.Contains(b.locked[c.spec], person) {
			out.Already = append(out.Already, c.id)
			continue
		}
		state := b.stateOf(c)
		switch state {
		case CardLocked:
			return Confirmed{}, fmt.Errorf("spec %s of task %s is already locked", c.spec, c.task)
		case CardSuperseded:
			if misses := b.misses(c); b.current(c) && misses != "" {
				return Confirmed{}, fmt.Errorf("card %s misses %s: wait for the checker's card with everything on it, and confirm that one", c.id, misses)
			}
			return Confirmed{}, fmt.Errorf("card %s is out of date: task %s has a newer spec, or the spec a newer card; read the queue again", c.id, c.task)
		}
		if b.inParts(c.task) {
			return Confirmed{}, fmt.Errorf("task %s: %w, and those are tasks of their own: %s", c.task, ErrInParts, listed(b.parts[c.task]))
		}
		if was, ok := cards[c.task]; ok {
			return Confirmed{}, fmt.Errorf("cards %s and %s are both on tests for task %s: lock one of them", was, c.id, c.task)
		}
		cards[c.task] = c.id
		if err := cf.covers(c); err != nil {
			return Confirmed{}, err
		}
		data := map[string]any{"problem": problemID, "task": c.task, "spec": c.spec, "specHash": c.specHash, "by": person,
			"card": c.id, "cardHash": c.hash, "createdAt": stamp(d.now())}
		if len(cf.Opened) > 0 {
			data["opened"] = anys(cf.Opened)
		}
		if len(cf.Accepted) > 0 {
			data["accepted"], data["why"] = anys(cf.Accepted), strings.TrimSpace(cf.Why)
		}
		if note = clip(note); note != "" {
			data["note"] = note
		}
		path := "locks/" + c.id + "-" + lockerID(person)
		writes = append(writes, dataapi.BatchWrite{Op: "create", Path: path, Data: data})
		out.Locks = append(out.Locks, path)
		if state == CardAgainst {
			against = append(against, c)
		}
	}
	back, err := d.sendsBack(ctx, b, problemID, against, Rejected{By: person, At: d.now()})
	if err != nil {
		return Confirmed{}, err
	}
	out.TurnedDown = back.down
	writes = append(writes, back.writes...)
	// A lock an earlier try wrote, which the projection didn't show yet,
	// conflicts: take it out and write the rest.
	for len(writes) > 0 {
		_, err := as.Commit(ctx, writes...)
		if err == nil {
			break
		}
		if status(err) == http.StatusForbidden {
			return Confirmed{}, fmt.Errorf("%w: only problem %s's lockers lock its specs, and never a spec that they or their own agent wrote: %w", ErrNotAllowed, problemID, err)
		}
		path, _ := conflict(err)
		i := slices.IndexFunc(writes, func(w dataapi.BatchWrite) bool { return w.Path == path })
		if i < 0 {
			return Confirmed{}, err
		}
		if handin, ok := strings.CutPrefix(path, "rejections/"); ok {
			out.TurnedDown = slices.DeleteFunc(out.TurnedDown, func(t TurnedDown) bool { return t.Handin == handin })
		} else {
			out.Already = append(out.Already, str(writes[i].Data, "card"))
			out.Locks = slices.DeleteFunc(out.Locks, func(p string) bool { return p == path })
		}
		writes = slices.Delete(writes, i, i+1)
	}
	for _, task := range back.done {
		d.reopen(ctx, problemID, task)
	}
	if len(out.Locks) > 0 {
		d.moved(problemID)
	}
	return out, nil
}

// covers checks that a locker's yes covers what its card asks for, as the
// rules do too: every test file opened, unless the card is ready, and every
// fake that blocks it accepted, with why.
func (cf Confirmation) covers(c card) error {
	state := c.state()
	if state == CardBlocked && len(c.acceptable) == 0 {
		return fmt.Errorf("card %s blocks the lock: %s", c.id, firstBlocking(c.body))
	}
	if state != CardBlocked && len(cf.Accepted) > 0 {
		return fmt.Errorf("card %s has no fakes to accept", c.id)
	}
	if missing := notOpened(c.testFiles, cf.Opened); state != CardReady && len(missing) > 0 {
		what := "is " + c.risk + " risk"
		if state == CardBlocked {
			what = "has fakes that got past its tests"
		}
		return fmt.Errorf("card %s %s: open each of its test files before confirming it (not yet: %s)", c.id, what, strings.Join(missing, ", "))
	}
	switch {
	case state != CardBlocked:
		return nil
	case !sameSet(cf.Accepted, c.acceptable):
		var names []string
		for _, f := range c.body.Acceptable() {
			names = append(names, f.Name+" ("+f.Patch+")")
		}
		return fmt.Errorf("card %s blocks the lock: these fakes passed every gate, so publish a spec whose tests catch them, or accept each of them, by its patch's hash, and no other: %s",
			c.id, strings.Join(names, ", "))
	}
	switch n := utf8.RuneCountInString(strings.TrimSpace(cf.Why)); {
	case n == 0:
		return fmt.Errorf("card %s: say why the fakes you accept are no reason to wait for a new version of the spec", c.id)
	case n > maxWhy:
		return fmt.Errorf("card %s: the reason is %d characters long, and a lock takes %d", c.id, n, maxWhy)
	}
	return nil
}

// maxWhy bounds the reason on a lock, as the contract does. A longer one is
// refused rather than cut: it says what a person agreed to.
const maxWhy = 1000

// anys is a set of strings as a document holds one: each once, in order.
func anys(set []string) []any {
	out := make([]any, 0, len(set))
	for _, s := range slices.Compact(slices.Sorted(slices.Values(set))) {
		out = append(out, s)
	}
	return out
}

// attacksWord is n attacks, in words.
func attacksWord(n int) string {
	if n == 1 {
		return "an attack"
	}
	return fmt.Sprintf("%d attacks", n)
}

// lockerID keeps a lock's id to the characters a document id takes,
// whatever the person's uid holds.
func lockerID(person string) string {
	h := sha256.Sum256([]byte(person))
	return hex.EncodeToString(h[:8])
}

func notOpened(files, opened []string) []string {
	var missing []string
	for _, f := range files {
		if !slices.Contains(opened, f) {
			missing = append(missing, f)
		}
	}
	return missing
}

func firstBlocking(c problems.Card) string {
	for _, f := range c.Findings {
		if f.Blocks {
			return f.Kind + ": " + f.Detail
		}
	}
	return "the spec check found something"
}
