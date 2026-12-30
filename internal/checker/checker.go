// Package checker is the platform's checker (issue #345): a workload that
// checks every hand-in to a shared problem against the spec it was handed
// in on, and records the verdict as the checker, the one principal the
// rules let write verdicts (examples/problems).
//
// A Worker finds hand-ins with no verdict, fetches the repository's branch
// and the hand-in's pull request into a local mirror, and runs the check
// through a Runner, which decides where the hand-in's code runs. When the
// spec pins a holdout, the check runs its hidden tests too, on at most
// three hand-ins: each run takes one of the holdout's three slots in the
// same transaction as the verdict, so a fourth can't be recorded. A
// passing verdict marks the hand-in verified, in that transaction too.
//
// The worker writes the lock cards too (issue #344): once a lock
// assistant has attacked a spec that waits for its lock, it runs the spec
// check with every attack on the spec, and the fakes that earlier versions
// let through, through a SpecRunner, and records the card as the checker,
// the one principal the rules let write cards.
//
// And it marks a task done once the pull request of a hand-in that passed
// has merged into the branch, so nobody has to (issue #347), and takes the
// task back if the branch reverts that soon after (issue #344), or if the
// pull request no longer merges (issue #646). Where a problem's hand-ins
// collect on a branch of their own until a release, it reads from that branch
// and the main one what became of each (issue #669). After each of these it
// brings the problem's live feed up to date, which also says what the checker
// is on while it is on it (issue #364).
package checker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/desk"
	"github.com/ns-consult/flyerbase/internal/drain"
	"github.com/ns-consult/flyerbase/internal/problems"
	"github.com/ns-consult/flyerbase/internal/query"
)

// HoldoutSlots is how many hand-ins one holdout judges. One bit leaks per
// hand-in, whether the hidden tests passed, so after three the holdout is
// spent and later hand-ins are checked without it.
const HoldoutSlots = 3

// HoldoutFile is the name a holdout's file has beside its sources.
const HoldoutFile = "holdout.yaml"

// Check names on a verdict the checker wrote without running the check:
// the hand-in or its spec can't be checked.
const (
	CheckHandin = "hand-in"
	CheckSpec   = "spec"
)

// CheckKnownFake is the check a hand-in fails when it passed every gate and
// makes a change that people know is wrong: that of a fake which its spec's
// locker accepted, or of an earlier hand-in that a person turned down or
// the branch reverted.
const CheckKnownFake = "known-fake"

// Warranty is how long after a task was marked done the checker still takes
// it back if the branch reverts its work.
const Warranty = 14 * 24 * time.Hour

// looksEvery is how often Run looks for reverted work, and for pull requests
// that no longer merge. It fetches the branch as long as any task has work
// under warranty, and every pull request that waits for its merge.
const looksEvery = 10 * time.Minute

// noWhy is the reason of a revert that gives none.
const noWhy = "The commit that reverted it doesn't say why."

// markDelay is more than the time between the checker's look at the branch
// and its mark on a task whose work merged. A revert may land in between.
const markDelay = time.Minute

// Worker checks the hand-ins to some problems.
type Worker struct {
	// Data reads and writes with the checker's own credentials: a
	// workload token with the checker role.
	Data desk.Client
	// Repo is where the hand-ins' pull requests are.
	Repo *Repo
	// Runner runs the hand-ins' checks.
	Runner Runner
	// Specs runs the spec checks for the lock cards. With none, Cards
	// writes no card.
	Specs SpecRunner
	// Problems are the ids of the problems whose hand-ins are checked.
	Problems []string
	// Protected are more paths no hand-in may change.
	Protected []string
	// TempDir holds each check's spec and holdout files: os.TempDir() by
	// default.
	TempDir string
	// Retry is the wait before a hand-in whose check couldn't run is
	// tried again, doubled on each failure up to an hour: a minute by
	// default.
	Retry time.Duration
	// Grace is how long the check it is on may go on once the context of
	// Run, Once or Cards has ended. With none, the check is cut off, and
	// the next checker starts it from the beginning.
	Grace time.Duration
	// Beside has Run check hand-ins and spec checks beside each other. Runner and
	// Specs have to be able to do both at the same time, such as a Sandbox that may
	// have more than one pod at work.
	Beside bool
	// CardsAtOnce is how many specs Run has checked at the same time, with Beside: 1 by
	// default. Specs has to be able to do as many.
	CardsAtOnce int
	// HandinsAtOnce is how many hand-ins Run checks at the same time, with Beside: 1 by
	// default. Runner has to be able to do as many.
	HandinsAtOnce int
	// Watch is how often Cards looks at the spec it is checking again, to
	// stop once nobody waits for its card: half a minute by default.
	Watch time.Duration
	// Log logs each check, each verdict and each hand-in that couldn't be
	// checked: slog.Default() by default.
	Log *slog.Logger
	// Now is the clock: time.Now by default.
	Now func() time.Time

	mu    sync.Mutex
	later map[string]retry

	// carding are the specs that a card is being made for, by path, and handing the tasks
	// that a hand-in is being checked for.
	carding, handing taken

	// tells is held by whoever writes to a live feed what the checker is on, and on has
	// that: what it told of last comes last.
	tells sync.Mutex
	on    []checking

	// conflicts are the hand-ins whose pull request conflicted at the last
	// look, by path, with its head then. Only Conflicting uses it.
	conflicts map[string]string
	// unmerged are the hand-ins whose pull request hadn't merged at the last
	// look, by path, with the branch's head then. Only merged uses it.
	unmerged map[string]string
	// landings are what became of the work on problems with a branch of their
	// own. Only cached uses it.
	landings map[string]landedAt
}

// retry is when a hand-in that couldn't be checked is tried again.
type retry struct {
	at       time.Time
	failures int
}

// taken is what somebody is on, such as the specs that cards are being made for. So no two
// of those who look for the next one at the same time find the same.
type taken struct {
	mu    sync.Mutex // held by whoever looks
	names map[string]bool
}

// next has find look for the next one, given the names of those that somebody is on. The one
// that it finds is the caller's until that calls through, which is nil if there is none: then
// find's name for it is empty.
func (t *taken) next(find func(taken map[string]bool) (name string, err error)) (through func(), err error) {
	// Whoever is through with one has seen what came of it, so nobody finds that here both
	// still to be done and free to be taken.
	t.mu.Lock()
	defer t.mu.Unlock()
	name, err := find(t.names)
	if err != nil || name == "" {
		return nil, err
	}
	if t.names == nil {
		t.names = map[string]bool{}
	}
	t.names[name] = true
	return func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		delete(t.names, name)
	}, nil
}

// Once checks every hand-in that has no verdict yet, oldest first, and
// returns how many verdicts it recorded. A hand-in whose check couldn't
// run is logged and tried again later; the error is the first problem
// that couldn't be read at all.
func (w *Worker) Once(ctx context.Context) (int, error) {
	for _, p := range w.Problems {
		w.idle(ctx, p)
	}
	work, cancel := drain.Context(ctx, w.Grace)
	defer cancel()
	_, recorded, err := w.handins(ctx, work, func() {})
	return recorded, err
}

// handins is Once at a moment when the checker may be on something, and also says how
// many it tried. It calls first before each of them. After ctx's end it takes no other,
// and the one it is on has until work ends. Of several beside each other, each checks
// other hand-ins (nextHandin).
func (w *Worker) handins(ctx, work context.Context, first func()) (tried, recorded int, err error) {
	for _, p := range w.Problems {
		// None is checked twice in a pass, even if its verdict doesn't show.
		was := map[string]bool{}
		for {
			h, through, err := w.nextHandin(ctx, p, was)
			if err != nil {
				return tried, recorded, fmt.Errorf("problem %s: %w", p, err)
			}
			if through == nil {
				break
			}
			was[h.Path] = true
			first()
			tried++
			w.log().InfoContext(ctx, "checking a hand-in", "handin", h.Path, "task", str(h.Data, "task"))
			w.says(work, p, str(h.Data, "task"), desk.ForHandin)(0, 0)
			ok, err := w.check(work, h)
			w.checked(work, p, str(h.Data, "task"), desk.ForHandin)
			switch {
			case err != nil:
				n := w.failed(h.Path)
				w.log().WarnContext(ctx, "hand-in not checked", "handin", h.Path, "failures", n, "err", err)
			case ok:
				w.done(h.Path)
				recorded++
			default:
				w.done(h.Path)
			}
			through()
		}
	}
	return tried, recorded, nil
}

// nextHandin finds the oldest hand-in of a problem that has no verdict yet, but for those
// that were tried, and those for a task that somebody checks one for right now: what comes
// of that may be all that the task needs. It is the caller's until that calls through, which
// is nil if there is none.
func (w *Worker) nextHandin(ctx context.Context, problem string, tried map[string]bool) (h dataapi.Doc, through func(), err error) {
	through, err = w.handing.next(func(taken map[string]bool) (string, error) {
		todo, err := w.pending(ctx, problem)
		if err != nil {
			return "", err
		}
		i := slices.IndexFunc(todo, func(h dataapi.Doc) bool { return !tried[h.Path] && !taken[str(h.Data, "task")] && w.due(h.Path) })
		if i < 0 {
			return "", nil
		}
		h = todo[i]
		return str(h.Data, "task"), nil
	})
	return h, through, err
}

// Run checks hand-ins, marks the tasks whose work has merged and writes the
// lock cards specs wait for, every interval until ctx ends and the check it
// is on then is done, or Grace is over. Now and then it also looks for
// merged work that was reverted, and for pull requests that no longer merge.
// A card takes many minutes and a hand-in's check a few, so the hand-ins and
// merges that come in while the checker is on a card go before its next run, if
// Specs has them do so (SpecJob.Between), and before the next card in any case:
// agents don't stand still while a whole roadmap's specs wait for their cards.
// To look at what merged or was left out takes seconds, and an agent may have
// that task back, so it does that before each hand-in too. After the hand-ins, and
// before the next run as well, go the cards of tests that an agent brought against
// a change (objections).
//
// With Beside none of these waits for another: cards are made, hand-ins and objections
// are checked, and the branches are looked at, all beside one another. So are as many
// cards as CardsAtOnce says, and as many hand-ins as HandinsAtOnce does.
//
// If it is on a card when ctx ends, it goes on with all of these until that is
// done: the checker that comes after it waits for that long. From then on it takes
// nothing more, and ends once it is through with what it is on: cards may be waiting,
// and only the checker that comes after it makes those.
func (w *Worker) Run(ctx context.Context, every time.Duration) {
	var looked time.Time
	marks := func(ctx context.Context) {
		if n, err := w.Merged(ctx); err != nil && ctx.Err() == nil {
			w.log().WarnContext(ctx, "looking for merged pull requests", "err", err, "marked", n)
		}
		if now := w.now(); now.Sub(looked) >= looksEvery {
			looked = now
			if n, err := w.Reverted(ctx); err != nil && ctx.Err() == nil {
				w.log().WarnContext(ctx, "looking for reverted work", "err", err, "found", n)
			}
			if n, err := w.Conflicting(ctx); err != nil && ctx.Err() == nil {
				w.log().WarnContext(ctx, "looking for pull requests that no longer merge", "err", err, "found", n)
			}
		}
	}
	handins := func(ctx, work context.Context, first func()) bool {
		tried, recorded, err := w.handins(ctx, work, first)
		if err != nil && ctx.Err() == nil {
			w.log().WarnContext(ctx, "checking hand-ins", "err", err, "recorded", recorded)
		}
		return tried > 0
	}
	objections := func(ctx, work context.Context, between func(context.Context, time.Duration) bool) bool {
		tried, written, err := w.objections(ctx, work, between)
		if err != nil && ctx.Err() == nil {
			w.log().WarnContext(ctx, "trying tests on the changes that they are against", "err", err, "written", written)
		}
		return tried > 0
	}
	idle := func(ctx context.Context) {
		for _, p := range w.Problems {
			w.idle(ctx, p)
		}
	}
	cards := func(between func(context.Context, time.Duration) bool) {
		if n, err := w.cards(ctx, between); err != nil && ctx.Err() == nil {
			w.log().WarnContext(ctx, "writing lock cards", "err", err, "written", n)
		}
	}
	if w.Beside {
		others := []func(takes, work context.Context){
			func(takes, _ context.Context) { idle(takes); marks(takes) },
			func(takes, work context.Context) { objections(takes, work, nothingBetween) },
		}
		for range max(1, w.HandinsAtOnce) {
			others = append(others, func(takes, work context.Context) { handins(takes, work, func() {}) })
		}
		w.beside(ctx, every, func() { cards(nothingBetween) }, others...)
		return
	}
	marked := func(ctx context.Context, grace time.Duration) bool {
		work, cancel := drain.Context(ctx, grace)
		defer cancel()
		was := handins(ctx, work, func() { marks(ctx) })
		marks(ctx)
		return was
	}
	between := func(ctx context.Context, grace time.Duration) bool {
		was := marked(ctx, grace)
		work, cancel := drain.Context(ctx, grace)
		defer cancel()
		return objections(ctx, work, marked) || was
	}
	for {
		idle(ctx)
		between(ctx, w.Grace)
		cards(between)
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
	}
}

// beside does cards, as often at the same time as CardsAtOnce says, and each of the others
// beside one another, every interval. After ctx's end the others take more for as long as a
// card is being made, and what they are on may go on for up to Grace.
func (w *Worker) beside(ctx context.Context, every time.Duration, cards func(), others ...func(takes, work context.Context)) {
	work, cancel := drain.Context(ctx, w.Grace)
	defer cancel()
	takes, noMore := context.WithCancel(work)
	defer noMore()
	var doing sync.WaitGroup
	for _, do := range others {
		doing.Go(func() {
			for {
				do(takes, work)
				select {
				case <-takes.Done():
					return
				case <-time.After(every):
				}
			}
		})
	}
	var carding sync.WaitGroup
	for range max(1, w.CardsAtOnce) {
		carding.Go(func() {
			for {
				cards()
				select {
				case <-ctx.Done():
					return
				case <-time.After(every):
				}
			}
		})
	}
	carding.Wait()
	noMore()
	doing.Wait()
}

// nothingBetween is for cards that nothing goes between.
func nothingBetween(context.Context, time.Duration) bool { return false }

// Cards writes the lock card each spec waits for, oldest spec first, and
// returns how many it wrote. A spec waits for its card while a lock
// assistant's attack on it isn't on its newest card
// (desk.Desk.WaitingForCards); the spec check runs with every attack on
// it, and the fakes that earlier versions of it let through, on the head
// of the branch, against which its hand-ins will be checked. One that was
// written against a change runs that too, on the commit that it passed on: the
// branch may have the change by now. A spec whose
// check couldn't run is logged and tried again later, as a hand-in is; the
// error is the first problem that couldn't be read at all. One that stops
// waiting for its card gets none.
func (w *Worker) Cards(ctx context.Context) (int, error) {
	return w.cards(ctx, nothingBetween)
}

// cards is Cards, and calls between once it is through with a spec, before it
// looks at what waits then. A spec's check may call it too (SpecJob.Between), in the time
// that the check has. Of several beside each other, each makes other cards (nextCard).
func (w *Worker) cards(ctx context.Context, between func(ctx context.Context, grace time.Duration) bool) (int, error) {
	if w.Specs == nil {
		return 0, nil
	}
	work, cancel := drain.Context(ctx, w.Grace)
	defer cancel()
	written := 0
	for _, p := range w.Problems {
		// A spec check can take long, so look at what waits before each.
		// None is checked twice in a pass, even if its card doesn't show.
		tried := map[string]bool{}
		for {
			cw, through, err := w.nextCard(ctx, p, tried)
			if err != nil {
				return written, fmt.Errorf("problem %s: %w", p, err)
			}
			if through == nil {
				break
			}
			ok, overtaken := w.writes(work, p, cw, between)
			through()
			if ok {
				written++
			}
			// One that another attack overtook waits for its next card
			// already.
			tried[cw.Spec.Path] = !overtaken
			between(ctx, w.Grace)
		}
	}
	return written, nil
}

// nextCard finds the spec of a problem that has waited longest for its card, but for those
// that were tried and those that somebody makes one for right now. It is the caller's until
// that calls through, which is nil if there is none.
func (w *Worker) nextCard(ctx context.Context, problem string, tried map[string]bool) (cw desk.CardWait, through func(), err error) {
	through, err = w.carding.next(func(taken map[string]bool) (string, error) {
		waits, err := (&desk.Desk{Data: w.Data}).WaitingForCards(ctx, problem)
		if err != nil {
			return "", err
		}
		i := slices.IndexFunc(waits, func(cw desk.CardWait) bool {
			// Those of tests against a change go beside them (objections).
			return !tried[cw.Spec.Path] && !taken[cw.Spec.Path] && w.due(cw.Spec.Path) && (cw.Against == nil || !w.Beside)
		})
		if i < 0 {
			return "", nil
		}
		cw = waits[i]
		return cw.Spec.Path, nil
	})
	return cw, through, err
}

// objections writes the cards that don't wait for the others, and says how many it
// tried: those of tests that an agent brought against a change. The change is on the
// problem's branch already, and a release and the next change for its task wait for
// what comes of them. Such a card takes a few runs, where another can take twenty. It
// calls between as cards does. After ctx's end it takes no other, and the one it is on has
// until work ends.
func (w *Worker) objections(ctx, work context.Context, between func(context.Context, time.Duration) bool) (tried, written int, err error) {
	if w.Specs == nil {
		return 0, 0, nil
	}
	for _, p := range w.Problems {
		waits, err := (&desk.Desk{Data: w.Data}).WaitingForCards(ctx, p)
		if err != nil {
			return tried, written, fmt.Errorf("problem %s: %w", p, err)
		}
		for _, cw := range waits {
			if cw.Against == nil || !w.due(cw.Spec.Path) {
				continue
			}
			if ctx.Err() != nil {
				return tried, written, ctx.Err()
			}
			tried++
			if ok, _ := w.writes(work, p, cw, between); ok {
				written++
			}
		}
	}
	return tried, written, nil
}

// writes has a spec checked that waits for its card, and says whether that is there now,
// and if not, whether the spec has stopped waiting for this one (errOvertaken).
func (w *Worker) writes(ctx context.Context, problem string, cw desk.CardWait, between func(context.Context, time.Duration) bool) (written, overtaken bool) {
	spec := cw.Spec.Path
	w.log().InfoContext(ctx, "checking a spec", "spec", spec, "task", str(cw.Spec.Data, "task"), "attacks", len(cw.Attacks), "earlier", len(cw.Earlier))
	written, err := w.card(ctx, problem, cw, between)
	w.checked(ctx, problem, str(cw.Spec.Data, "task"), desk.ForCard)
	switch {
	case errors.Is(err, errOvertaken):
		w.log().InfoContext(ctx, "card given up", "spec", spec, "attacks", len(cw.Attacks), "err", err)
	case err != nil:
		n := w.failed(spec)
		w.log().WarnContext(ctx, "card not written", "spec", spec, "attacks", len(cw.Attacks), "failures", n, "err", err)
		return false, false
	}
	w.done(spec)
	return written, err != nil
}

// errOvertaken means the spec stopped waiting for its card while its check
// ran: a newer version has replaced it, another attack on it came in, its
// task isn't open anymore, or another checker's card is there. The card
// wouldn't count, or nobody would look at it.
var errOvertaken = errors.New("nobody waits for this card anymore")

// specCheck runs the spec check j for the card cw waits for, and stops it
// with errOvertaken once cw's spec doesn't wait for that card anymore.
func (w *Worker) specCheck(ctx context.Context, problem string, cw desk.CardWait, j SpecJob) (*problems.Card, error) {
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	every := w.Watch
	if every <= 0 {
		every = 30 * time.Second
	}
	go func() {
		look := time.NewTicker(every)
		defer look.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-look.C:
			}
			waits, err := (&desk.Desk{Data: w.Data}).WaitingForCards(ctx, problem)
			switch {
			case ctx.Err() != nil:
				return
			case err != nil:
				w.log().WarnContext(ctx, "looking whether a spec still waits for its card", "spec", cw.Spec.Path, "err", err)
			case !slices.ContainsFunc(waits, func(x desk.CardWait) bool {
				return x.Spec.Path == cw.Spec.Path && len(x.Attacks) == len(cw.Attacks)
			}):
				stop(errOvertaken)
				return
			}
		}
	}()
	card, err := w.Specs.SpecCheck(ctx, j)
	if err != nil && errors.Is(context.Cause(ctx), errOvertaken) {
		return nil, errOvertaken
	}
	return card, err
}

// card runs the spec check of a spec that waits for its card, and writes
// the card. It reports false when another checker wrote the same card
// first.
func (w *Worker) card(ctx context.Context, problem string, cw desk.CardWait, between func(context.Context, time.Duration) bool) (bool, error) {
	id, m := path.Base(cw.Spec.Path), cw.Spec.Data
	hash, task := str(m, "hash"), str(m, "task")
	tmp, err := os.MkdirTemp(w.TempDir, "flyerbase-checker-")
	if err != nil {
		return false, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	spec, err := LoadSpec(filepath.Join(tmp, "spec"), str(m, "body"), m["files"])
	switch {
	case err != nil:
		return false, fmt.Errorf("spec %s: %w", id, err)
	case spec.SHA256 != hash:
		return false, fmt.Errorf("spec %s's file has sha256 %.12s, not the %.12s it says", id, spec.SHA256, hash)
	case spec.Spec.Problem != problem || spec.Metadata.Name != task:
		return false, fmt.Errorf("spec %s is for problem %s task %s, not problem %s task %s", id, spec.Spec.Problem,
			spec.Metadata.Name, problem, task)
	}
	repo, err := w.repo(ctx, problem)
	if err != nil {
		return false, err
	}
	j := SpecJob{Spec: spec, Repo: repo.Dir, Fakes: cw.Earlier, Attacks: cw.Attacks, OneIsEnough: cw.OneIsEnough, Step: w.says(ctx, problem, task, desk.ForCard)}
	var one sync.Mutex
	j.Between = func() bool { // the others that come while one is at it go on
		if !one.TryLock() {
			return false
		}
		defer one.Unlock()
		return between(ctx, 0)
	}
	if j.Base, err = repo.Head(ctx); err != nil {
		return false, err
	}
	if cw.Against != nil {
		h, err := w.Data.Get(ctx, "handins/"+cw.Against.Handin)
		if err != nil {
			return false, err
		}
		if onBoard(h) { // which no fetch brings
			if _, err := w.workOf(ctx, repo, h); err != nil {
				return false, err
			}
		}
		if j.Base, j.Against, err = repo.passed(ctx, *cw.Against); err != nil {
			return false, err
		}
	}
	card, err := w.specCheck(ctx, problem, cw, j)
	if err != nil {
		return false, err
	}
	if err := cardFor(card, j, cw); err != nil {
		return false, err
	}
	p, data, err := desk.CardDoc(*card, id, w.now())
	if err != nil {
		return false, err
	}
	res, err := w.Data.Commit(ctx, dataapi.BatchWrite{Op: "create", Path: p, Data: data})
	if err != nil {
		var e *desk.Error
		if errors.As(err, &e) && e.Status == http.StatusConflict && e.Path == p {
			return false, nil
		}
		return false, fmt.Errorf("write card %s: %w", p, err)
	}
	w.log().InfoContext(ctx, "card", "spec", cw.Spec.Path, "task", task, "lockable", card.Lockable, "risk", card.Risk.Level,
		"attacks", len(cw.Attacks))
	// Wait for the projection to show the card, so the next look at the
	// problem doesn't find the spec waiting for it still.
	if len(res.Writes) > 0 {
		if _, err := w.Data.GetAt(ctx, p, res.Writes[0].Version); err != nil {
			w.log().WarnContext(ctx, "read back the card", "card", p, "err", err)
		}
	}
	return true, nil
}

// cardFor checks the runner's card is the spec check j that cw waits for. The
// desk takes a card that misses an attack, a fake of an earlier version or the
// change that the spec was written against for no card, so the spec would wait
// for its card again.
func cardFor(c *problems.Card, j SpecJob, cw desk.CardWait) error {
	spec := j.Spec
	switch {
	case c == nil:
		return errors.New("the runner returned no card")
	case c.Problem != spec.Spec.Problem || c.Task != spec.Metadata.Name || c.Spec.SHA256 != spec.SHA256:
		return fmt.Errorf("the runner's card is for problem %s task %s spec %.12s, not problem %s task %s spec %.12s",
			c.Problem, c.Task, c.Spec.SHA256, spec.Spec.Problem, spec.Metadata.Name, spec.SHA256)
	case c.Base != j.Base:
		return fmt.Errorf("the runner's card is on base %.12s, not %.12s", c.Base, j.Base)
	case (c.Against == nil) != (j.Against == nil), c.Against != nil && (c.Against.Handin != j.Against.Name || c.Against.Patch != sha(string(j.Against.Patch))):
		return errors.New("the runner's card doesn't say what the change did that the spec was written against")
	}
	for _, a := range cw.Attacks {
		if !slices.ContainsFunc(c.Assistants, func(x problems.AssistantCheck) bool { return x.Attack == a.ID && x.Hash == a.Hash }) {
			return fmt.Errorf("the runner's card doesn't run attack %s", a.ID)
		}
	}
	for _, f := range cw.Earlier {
		if !slices.ContainsFunc(c.Fakes, func(x problems.FakeCheck) bool { return x.Patch == sha(string(f.Patch)) }) {
			return fmt.Errorf("the runner's card doesn't run fake %s of an earlier version", f.Label())
		}
	}
	return nil
}

// Merged marks each task done that has a hand-in on its locked spec that
// passed and whose pull request has merged since, and returns how many it
// marked. The branch says what has merged, so this needs no access to the
// forge. A task whose spec nobody passed stays open, whatever merges. One
// that couldn't be looked at is logged and tried again later, as a hand-in
// is; the error is the first problem that couldn't be read at all, or the
// branch.
//
// The tasks of a problem whose hand-ins collect on a branch of their own move
// along with that instead (collected), and count among those marked.
func (w *Worker) Merged(ctx context.Context) (int, error) {
	marked, branch := 0, ""
	d := &desk.Desk{Data: w.Data}
	for _, p := range w.Problems {
		own, err := w.ownBranch(ctx, d, p)
		if err != nil {
			return marked, fmt.Errorf("problem %s: %w", p, err)
		}
		if own != "" {
			n, err := w.collected(ctx, d, p, own)
			marked += n
			if err != nil {
				return marked, fmt.Errorf("problem %s: %w", p, err)
			}
			continue
		}
		handins, err := d.Unmerged(ctx, p)
		if err != nil {
			return marked, fmt.Errorf("problem %s: %w", p, err)
		}
		for _, h := range handins {
			if !w.due(h.Handin.Path) {
				continue
			}
			if branch == "" {
				if branch, err = w.Repo.Head(ctx); err != nil {
					return marked, err
				}
			}
			ok, err := w.merged(ctx, h, branch)
			if err != nil {
				n := w.failed(h.Handin.Path)
				w.log().WarnContext(ctx, "can't tell whether a hand-in has merged", "handin", h.Handin.Path, "failures", n, "err", err)
				continue
			}
			w.done(h.Handin.Path)
			if ok {
				marked++
				w.track(ctx, p)
			}
		}
	}
	return marked, nil
}

// merged marks a hand-in's task done if its pull request has merged into
// the branch, whose head is branch, since it was checked. It reports false
// when it hasn't, and when the task has changed since it was read: then the
// next look decides.
func (w *Worker) merged(ctx context.Context, h desk.Passed, branch string) (bool, error) {
	if w.unmerged[h.Handin.Path] == branch {
		return false, nil // the branch has nothing new since the last look
	}
	on, err := w.workOf(ctx, w.Repo, h.Handin)
	if err != nil {
		return false, err
	}
	ok, err := w.Repo.Merged(ctx, on.pull, str(h.Verdict.Data, "head"), str(h.Verdict.Data, "base"), branch)
	if err != nil {
		return false, err
	}
	if !ok {
		if w.unmerged == nil {
			w.unmerged = map[string]string{}
		}
		w.unmerged[h.Handin.Path] = branch
		return false, nil
	}
	_, err = w.Data.Commit(ctx, dataapi.BatchWrite{Op: "update", Path: h.Task.Path, Data: map[string]any{"status": "done"},
		UpdateMask: []string{"status"}, IfVersion: &h.Task.Version})
	var e *desk.Error
	if errors.As(err, &e) && e.Status == http.StatusConflict {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("mark %s done: %w", h.Task.Path, err)
	}
	w.log().InfoContext(ctx, "merged", "task", h.Task.Path, "handin", h.Handin.Path, "pull", on.pull)
	return true, nil
}

// Reverted takes back the work that the branch has reverted since it
// merged, within Warranty of its task being marked done, and returns on how
// many tasks it found some. Each hand-in whose work is gone gets a rejection,
// as if a person had turned it down, with the commit that reverted it and
// what that says. Its task is open again, unless another hand-in's work
// still stands. A task that couldn't be looked at is logged and tried again
// later; the error is the first problem that couldn't be read at all, or
// the branch. Problems whose hand-ins collect on a branch of their own are up
// to Merged.
func (w *Worker) Reverted(ctx context.Context) (int, error) {
	found, branch := 0, ""
	d := &desk.Desk{Data: w.Data}
	for _, p := range w.Problems {
		if own, err := w.ownBranch(ctx, d, p); err != nil {
			return found, fmt.Errorf("problem %s: %w", p, err)
		} else if own != "" {
			continue
		}
		passed, err := d.Passed(ctx, p, w.now().Add(-Warranty))
		if err != nil {
			return found, fmt.Errorf("problem %s: %w", p, err)
		}
		var tasks []string
		of := map[string][]desk.Passed{}
		for _, h := range passed {
			if of[h.Task.Path] == nil {
				tasks = append(tasks, h.Task.Path)
			}
			of[h.Task.Path] = append(of[h.Task.Path], h)
		}
		for _, t := range tasks {
			if !w.due(t) {
				continue
			}
			if branch == "" {
				if branch, err = w.Repo.Head(ctx); err != nil {
					return found, err
				}
			}
			ok, err := w.reverted(ctx, of[t], branch)
			if err != nil {
				n := w.failed(t)
				w.log().WarnContext(ctx, "can't tell whether a task's work was reverted", "task", t, "failures", n, "err", err)
				continue
			}
			w.done(t)
			if ok {
				found++
				w.track(ctx, p)
			}
		}
	}
	return found, nil
}

// reverted looks for reverts of the hand-ins that passed on one task, on the
// branch whose head is branch, and reports whether it recorded any. It
// doesn't when the task, or what was said of one of the hand-ins, has
// changed since they were read: then the next look decides.
func (w *Worker) reverted(ctx context.Context, passed []desk.Passed, branch string) (bool, error) {
	task, stands, news := passed[0].Task, false, false
	marked := str(task.Data, "status") == "done"
	var writes []dataapi.BatchWrite
	var reverts []string
	for _, h := range passed {
		on, err := w.workOf(ctx, w.Repo, h.Handin)
		if err != nil {
			return false, err
		}
		l, err := w.Repo.Landed(ctx, on.pull, str(h.Verdict.Data, "head"), str(h.Verdict.Data, "base"), branch)
		if err != nil {
			return false, err
		}
		if l == nil || l.Revert == nil {
			stands = stands || l != nil
			continue
		}
		if no := h.Rejected; no != nil && !no.Unfit() {
			// Whoever marked the task done after this revert knew of it.
			news = news || marked && l.Revert.At.After(task.UpdateTime.Add(-markDelay))
			continue
		}
		news = true
		id := path.Base(h.Handin.Path)
		reverts = append(reverts, fmt.Sprintf("%s: %s in %s", id, on, l.Revert.Commit))
		writes = append(writes, dataapi.BatchWrite{Op: "create", Path: "rejections/" + id, Data: map[string]any{
			"problem": str(h.Handin.Data, "problem"), "task": path.Base(task.Path), "handin": id, "specHash": str(h.Handin.Data, "specHash"),
			"commit": l.Revert.Commit, "reason": firstOf(l.Revert.Why, noWhy),
			"createdAt": w.now().UTC().Format(time.RFC3339Nano)}})
	}
	if news && !stands {
		// One that was open all along stays as it is.
		writes = append(writes, dataapi.BatchWrite{Op: "update", Path: task.Path, Data: map[string]any{"status": "open"},
			UpdateMask: []string{"status"}, IfVersion: &task.Version})
	}
	if len(writes) == 0 {
		return false, nil
	}
	_, err := w.Data.Commit(ctx, writes...)
	var e *desk.Error
	if errors.As(err, &e) && e.Status == http.StatusConflict {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("take back %s: %w", task.Path, err)
	}
	w.log().InfoContext(ctx, "reverted", "task", task.Path, "handins", reverts, "stillDone", marked && stands)
	return true, nil
}

// feed does something with a problem's live feed. What the checker does
// stands without it: the desk's sweep makes up for a move that couldn't be
// written, and the next round for what the feed still says the checker is on.
func (w *Worker) feed(ctx context.Context, problem string, do func(ctx context.Context, d *desk.Desk) error) {
	if err := do(ctx, &desk.Desk{Data: w.Data, Now: w.now}); err != nil && ctx.Err() == nil {
		w.log().WarnContext(ctx, "live feed not written", "problem", problem, "err", err)
	}
}

// track brings a problem's live feed up to date after the checker moved one
// of its tasks.
func (w *Worker) track(ctx context.Context, problem string) {
	w.feed(ctx, problem, func(ctx context.Context, d *desk.Desk) error { return d.Track(ctx, problem) })
}

// sayWithin is how long a check waits for the live feed to say what it is on.
const sayWithin = 2 * time.Second

// checking is what the checker is on, for one problem.
type checking struct {
	problem string
	desk.Checking
}

// says returns what tells a problem's live feed that the checker is on a
// task's card or hand-in, and which run of it, from the first call on until
// checked.
func (w *Worker) says(ctx context.Context, problem, task, what string) func(step, steps int) {
	since := w.now()
	return func(step, steps int) {
		w.tells.Lock()
		defer w.tells.Unlock()
		w.offIt(problem, task, what)
		w.on = append(w.on, checking{problem, desk.Checking{Task: task, For: what, Step: step, Steps: steps, Since: since, At: w.now()}})
		w.feed(ctx, problem, func(ctx context.Context, d *desk.Desk) error {
			ctx, cancel := context.WithTimeout(ctx, sayWithin)
			defer cancel()
			return d.Checking(ctx, problem, w.onNow(problem)...)
		})
	}
}

// onNow is what the checker is on for a problem, what it told of last at the end.
func (w *Worker) onNow(problem string) []desk.Checking {
	var out []desk.Checking
	for _, c := range w.on {
		if c.problem == problem {
			out = append(out, c.Checking)
		}
	}
	return out
}

func (w *Worker) offIt(problem, task, what string) {
	w.on = slices.DeleteFunc(w.on, func(c checking) bool { return c.problem == problem && c.Task == task && c.For == what })
}

// checked brings a problem's live feed up to date once the checker is
// through with something that it said it was on, whatever came of it.
func (w *Worker) checked(ctx context.Context, problem, task, what string) {
	w.tells.Lock()
	defer w.tells.Unlock()
	w.offIt(problem, task, what)
	w.feed(ctx, problem, func(ctx context.Context, d *desk.Desk) error { return d.Checked(ctx, problem, w.onNow(problem)...) })
}

// idle takes back what a problem's live feed says the checker is on, at a
// moment when it is on nothing: a checker that was cut off, or that couldn't
// write its last word, left it there.
func (w *Worker) idle(ctx context.Context, problem string) {
	w.tells.Lock()
	defer w.tells.Unlock()
	if len(w.onNow(problem)) > 0 {
		return
	}
	w.feed(ctx, problem, func(ctx context.Context, d *desk.Desk) error {
		if f, err := d.Feed(ctx, problem); err != nil || f.Checking == nil && len(f.Checks) == 0 {
			return err
		}
		return d.Checked(ctx, problem)
	})
}

// pending lists the problem's hand-ins that have no verdict, oldest first.
func (w *Worker) pending(ctx context.Context, problem string) ([]dataapi.Doc, error) {
	handins, err := w.byProblem(ctx, "handins", problem)
	if err != nil {
		return nil, err
	}
	verdicts, err := w.byProblem(ctx, "verdicts", problem)
	if err != nil {
		return nil, err
	}
	judged := map[string]bool{}
	for _, v := range verdicts {
		judged[path.Base(v.Path)] = true
	}
	var todo []dataapi.Doc
	for _, h := range handins {
		if !judged[path.Base(h.Path)] {
			todo = append(todo, h)
		}
	}
	oldestFirst(todo)
	return todo, nil
}

// oldestFirst sorts hand-ins by when they were handed in, and those handed
// in at once by path, so every checker takes them in the same order.
func oldestFirst(docs []dataapi.Doc) {
	sort.SliceStable(docs, func(i, j int) bool {
		a, b := str(docs[i].Data, "createdAt"), str(docs[j].Data, "createdAt")
		if a != b {
			return a < b
		}
		return docs[i].Path < docs[j].Path
	})
}

func (w *Worker) byProblem(ctx context.Context, collection, problem string) ([]dataapi.Doc, error) {
	return w.Data.OfProblem(ctx, collection, problem)
}

func (w *Worker) byTask(ctx context.Context, collection, task string) ([]dataapi.Doc, error) {
	return w.Data.Query(ctx, query.Query{Collection: collection, Where: []query.Filter{{Field: "task", Op: "==", Value: task}}})
}

// refusal is a hand-in the checker can't check, for a reason its author
// should know: a verdict that fails on one check, named for whose fault it
// is.
type refusal struct {
	check, detail string
}

func (r *refusal) Error() string { return r.check + ": " + r.detail }

func refuse(check, format string, args ...any) error {
	return &refusal{check: check, detail: fmt.Sprintf(format, args...)}
}

// errWaiting means the hand-in can't be checked yet, such as when its
// spec pins a holdout nobody has stored: no verdict, and a later try.
var errWaiting = errors.New("not ready to check")

// check checks one hand-in and records its verdict. It reports false when
// another checker recorded one first.
func (w *Worker) check(ctx context.Context, h dataapi.Doc) (bool, error) {
	id := path.Base(h.Path)
	task, specHash := str(h.Data, "task"), str(h.Data, "specHash")
	tmp, err := os.MkdirTemp(w.TempDir, "flyerbase-checker-")
	if err != nil {
		return false, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()

	c := &handinCheck{w: w, h: h, id: id, task: task, specHash: specHash, tmp: tmp}
	res, err := c.run(ctx)
	var r *refusal
	switch {
	case errors.As(err, &r):
		// Name the spec's files as the spec does, not where this check
		// put them.
		r.detail = strings.ReplaceAll(r.detail, tmp+string(filepath.Separator), "")
		return w.record(ctx, c, nil, r)
	case err != nil:
		return false, err
	}
	return w.record(ctx, c, &res, nil)
}

// handinCheck is one hand-in on its way through the checker.
type handinCheck struct {
	w             *Worker
	h             dataapi.Doc
	id, task, tmp string
	specHash      string
	spec          problems.Loaded
	holdout       *problems.LoadedHoldout
	slot          int  // the holdout slot the hidden tests' run takes
	spent         bool // the spec's holdout has judged HoldoutSlots hand-ins
	pinned        bool // the spec pins a holdout
	// known are the changes that get past the spec's tests and that people
	// know are wrong, by their change id, each with how they know.
	known      map[string]string
	base, head string
}

func (c *handinCheck) run(ctx context.Context) (Result, error) {
	repo, err := c.w.repo(ctx, str(c.h.Data, "problem"))
	if err != nil {
		return Result{}, err
	}
	on, err := c.w.workOf(ctx, repo, c.h)
	if errors.Is(err, errWork) {
		return Result{}, &refusal{check: CheckHandin, detail: err.Error()}
	} else if err != nil {
		return Result{}, err
	}
	if err := c.loadSpec(ctx); err != nil {
		return Result{}, err
	}
	if err := c.loadHoldout(ctx); err != nil {
		return Result{}, err
	}
	if c.base, c.head, err = repo.fetchWork(ctx, on); err != nil {
		if errors.Is(err, ErrNoPullRequest) {
			return Result{}, &refusal{check: CheckHandin, detail: err.Error()}
		}
		return Result{}, err
	}
	res, err := c.w.Runner.Run(ctx, Job{Spec: c.spec, Holdout: c.holdout, Repo: repo.Dir, Base: c.base, Head: c.head,
		Protected: c.w.Protected})
	var unusable *problems.HoldoutError
	switch {
	case errors.As(err, &unusable):
		// What's wrong with a holdout can name its hidden tests, so it
		// goes to the log and never on the verdict the hand-in's author
		// reads. loadHoldout checked it already, so this is the runner's.
		return Result{}, fmt.Errorf("the runner couldn't use holdout %.12s: %w", c.spec.Spec.Tests.Holdout, err)
	case errors.Is(err, problems.ErrSpec):
		return Result{}, &refusal{check: CheckSpec, detail: err.Error()}
	case err != nil:
		return Result{}, err
	case res.Verdict == nil:
		return Result{}, errors.New("the runner returned no verdict")
	case res.Verdict.Task != c.spec.Metadata.Name || res.Verdict.Spec.SHA256 != c.specHash:
		return Result{}, fmt.Errorf("the runner's verdict is for task %s spec %.12s, not task %s spec %.12s",
			res.Verdict.Task, res.Verdict.Spec.SHA256, c.spec.Metadata.Name, c.specHash)
	case c.holdout == nil && res.Hidden != nil:
		return Result{}, errors.New("the runner ran hidden tests the check didn't give it")
	case res.Verdict.Passed && c.known[res.Verdict.Patch.ChangeID] != "":
		// It stays a verdict of the gates that ran, so that hidden tests
		// that ran take their slot.
		res.Verdict.Passed = false
		res.Verdict.Gates = append(res.Verdict.Gates, problems.Gate{Name: CheckKnownFake, Detail: c.known[res.Verdict.Patch.ChangeID]})
	}
	return res, nil
}

// loadSpec finds the spec the hand-in names among its task's, checks that
// someone locked it, and writes it with its locked tests into the check's
// directory.
func (c *handinCheck) loadSpec(ctx context.Context) error {
	specs, err := c.w.byTask(ctx, "specs", c.task)
	if err != nil {
		return err
	}
	var spec *dataapi.Doc
	for i := range specs {
		if str(specs[i].Data, "hash") == c.specHash {
			spec = &specs[i]
			break
		}
	}
	if spec == nil {
		return refuse(CheckSpec, "task %s has no spec %.12s", c.task, c.specHash)
	}
	locks, err := c.w.byTask(ctx, "locks", c.task)
	if err != nil {
		return err
	}
	locked := false
	c.known = map[string]string{}
	for _, l := range locks {
		if str(l.Data, "specHash") != c.specHash {
			continue
		}
		locked = true
		if patches, ok := l.Data["accepted"].([]any); ok {
			if err := c.knowAccepted(ctx, str(l.Data, "card"), patches); err != nil {
				return err
			}
		}
	}
	if !locked {
		return refuse(CheckSpec, "nobody has locked spec %.12s of task %s, so there is nothing agreed to check against", c.specHash, c.task)
	}
	if err := c.knowRejected(ctx, *spec); err != nil {
		return err
	}
	if c.spec, err = LoadSpec(filepath.Join(c.tmp, "spec"), str(spec.Data, "body"), spec.Data["files"]); err != nil {
		return refuse(CheckSpec, "spec %.12s: %v", c.specHash, err)
	}
	if c.spec.SHA256 != c.specHash {
		return refuse(CheckSpec, "spec %.12s's file has sha256 %.12s", c.specHash, c.spec.SHA256)
	}
	if c.spec.Spec.Problem != str(c.h.Data, "problem") || c.spec.Metadata.Name != c.task {
		return refuse(CheckSpec, "spec %.12s is for problem %s task %s, not problem %s task %s", c.specHash,
			c.spec.Spec.Problem, c.spec.Metadata.Name, str(c.h.Data, "problem"), c.task)
	}
	return nil
}

// knowAccepted adds the changes of the fakes on a lock card whose patches a
// lock accepted. A hand-in's own patch text is git's, and a fake's is as its
// lock assistant wrote it, so only the ids say whether both make the same
// change.
func (c *handinCheck) knowAccepted(ctx context.Context, card string, patches []any) error {
	d, err := c.w.Data.Get(ctx, "cards/"+card)
	if err != nil {
		return fmt.Errorf("card %s, which a lock of task %s names: %w", card, c.task, err)
	}
	var body problems.Card
	if err := json.Unmarshal([]byte(str(d.Data, "body")), &body); err != nil {
		return fmt.Errorf("card %s: %w", card, err)
	}
	for _, f := range body.Fakes {
		if f.ChangeID != "" && slices.Contains(patches, any(f.Patch)) {
			c.known[f.ChangeID] = "this makes the same change as a wrong fix that a lock assistant wrote, and that the person who locked the spec knew its tests let through"
		}
	}
	return nil
}

// knowRejected adds the changes of the hand-ins that passed the spec, or one that
// it adds to, and that a person turned down or the branch reverted. Nothing was
// wrong with one that only stopped fitting in with the rest of the branch: once
// that has changed, the same change may be right. Nor does it add one that whoever
// made it took back, which nobody else has judged.
func (c *handinCheck) knowRejected(ctx context.Context, spec dataapi.Doc) error {
	rejections, err := c.w.byTask(ctx, "rejections", c.task)
	if err != nil || len(rejections) == 0 {
		return err
	}
	passed, err := (&desk.Desk{Data: c.w.Data}).Line(ctx, spec)
	if err != nil {
		return fmt.Errorf("the versions that spec %.12s adds to: %w", c.specHash, err)
	}
	for _, r := range rejections {
		if !slices.Contains(passed, str(r.Data, "specHash")) || str(r.Data, "conflictsWith") != "" || r.Data["broke"] != nil || r.Data["takenBack"] != nil {
			continue
		}
		id := str(r.Data, "handin")
		v, err := c.w.Data.Get(ctx, "verdicts/"+id)
		if err != nil {
			return fmt.Errorf("the verdict on hand-in %s, which was turned down: %w", id, err)
		}
		var body problems.Verdict
		if err := json.Unmarshal([]byte(str(v.Data, "body")), &body); err != nil {
			return fmt.Errorf("the verdict on hand-in %s: %w", id, err)
		}
		how := "a person turned this change down after it had passed: "
		if str(r.Data, "commit") != "" {
			how = "this change was merged before, and then reverted: "
		}
		if body.Patch.ChangeID != "" {
			c.known[body.Patch.ChangeID] = how + str(r.Data, "reason")
		}
	}
	return nil
}

// loadHoldout finds the holdout the spec pins and, unless it has judged
// HoldoutSlots hand-ins already, the slot this hand-in's run takes. A
// holdout nobody stored, or one that can't be used, makes the hand-in
// wait: why goes to the log, never on a verdict, because it can name the
// hidden tests.
func (c *handinCheck) loadHoldout(ctx context.Context) error {
	pin := c.spec.Spec.Tests.Holdout
	if pin == "" {
		return nil
	}
	c.pinned = true
	runs, err := c.w.byTask(ctx, "holdoutRuns", c.task)
	if err != nil {
		return err
	}
	taken := 0
	for _, r := range runs {
		if str(r.Data, "holdout") == pin {
			taken++
		}
	}
	if taken >= HoldoutSlots {
		c.spent = true
		return nil
	}
	c.slot = taken + 1
	docs, err := c.w.byTask(ctx, "holdouts", c.task)
	if err != nil {
		return err
	}
	var unusable error
	for i, d := range docs {
		body := str(d.Data, "body")
		if sha(body) != pin {
			if str(d.Data, "hash") == pin {
				unusable = errors.Join(unusable, fmt.Errorf("%s: its file's sha256 is %.12s, not the %.12s it says", d.Path, sha(body), pin))
			}
			continue // another holdout, or not what its writer said
		}
		h, err := c.useHoldout(filepath.Join(c.tmp, "holdout-"+strconv.Itoa(i)), body, d.Data["files"])
		if err != nil {
			unusable = errors.Join(unusable, fmt.Errorf("%s: %w", d.Path, err))
			continue // another copy may have the right sources
		}
		c.holdout = &h
		return nil
	}
	if unusable != nil {
		return fmt.Errorf("%w: holdout %.12s of task %s can't be used: %w", errWaiting, pin, c.task, unusable)
	}
	return fmt.Errorf("%w: spec %.12s pins holdout %.12s, which nobody has stored for task %s", errWaiting, c.specHash, pin, c.task)
}

// useHoldout writes a holdout's file and sources into dir, and checks that
// the spec can be checked with it.
func (c *handinCheck) useHoldout(dir, body string, sources any) (problems.LoadedHoldout, error) {
	file, err := writeFiles(dir, HoldoutFile, body, sources)
	if err != nil {
		return problems.LoadedHoldout{}, err
	}
	h, err := problems.LoadHoldout(file)
	if err != nil {
		return problems.LoadedHoldout{}, err
	}
	if err := c.spec.CheckHoldout(h); err != nil {
		return problems.LoadedHoldout{}, err
	}
	return h, nil
}

// record writes the verdict, the holdout's run when hidden tests ran, and
// verified on a pass, all in one transaction. It reports false when
// another checker recorded a verdict first.
func (w *Worker) record(ctx context.Context, c *handinCheck, res *Result, r *refusal) (bool, error) {
	now := w.now().UTC().Format(time.RFC3339Nano)
	v := map[string]any{"problem": str(c.h.Data, "problem"), "task": c.task, "handin": c.id, "specHash": c.specHash,
		"outcome": "fail", "createdAt": now}
	for _, k := range []string{"author", "agent"} {
		if s := str(c.h.Data, k); s != "" {
			v[k] = s
		}
	}
	writes := []dataapi.BatchWrite{{Op: "create", Path: "verdicts/" + c.id, Data: v}}
	if r != nil {
		v["checks"] = []any{map[string]any{"name": r.check, "passed": false, "detail": r.detail}}
	} else {
		if err := verdictFields(v, res.Verdict); err != nil {
			return false, err
		}
		if c.pinned {
			hd := map[string]any{"ran": res.Hidden != nil}
			if res.Hidden != nil {
				hd["passed"] = res.Hidden.Passed
			}
			if c.spent {
				hd["spent"] = true
			}
			v["holdout"] = hd
		}
		if res.Hidden != nil {
			report, err := compactJSON(res.Hidden, maxBody)
			if err != nil {
				return false, err
			}
			writes = append(writes, dataapi.BatchWrite{Op: "create", Path: runPath(c.task, c.spec.Spec.Tests.Holdout, c.slot),
				Data: map[string]any{"problem": str(c.h.Data, "problem"), "task": c.task, "handin": c.id,
					"holdout": c.spec.Spec.Tests.Holdout, "slot": c.slot, "passed": res.Hidden.Passed, "report": report,
					"createdAt": now}})
		}
		if res.Verdict.Passed {
			v["outcome"] = "pass"
			writes = append(writes, dataapi.BatchWrite{Op: "update", Path: c.h.Path, Data: map[string]any{"verified": true},
				UpdateMask: []string{"verified"}})
		}
	}
	res2, err := w.Data.Commit(ctx, writes...)
	if err != nil {
		var e *desk.Error
		if errors.As(err, &e) && e.Status == http.StatusConflict && e.Path == "verdicts/"+c.id {
			return false, nil
		}
		return false, fmt.Errorf("record the verdict on %s: %w", c.h.Path, err)
	}
	w.log().InfoContext(ctx, "verdict", "handin", c.h.Path, "task", c.task, "outcome", v["outcome"], "holdout", v["holdout"])
	// Wait for the projection to show the writes, so the next hand-in's
	// count of the holdout's runs includes this one.
	var top uint64
	for _, wr := range res2.Writes {
		top = max(top, wr.Version)
	}
	if _, err := w.Data.GetAt(ctx, "verdicts/"+c.id, top); err != nil {
		w.log().WarnContext(ctx, "read back the verdict", "handin", c.h.Path, "err", err)
	}
	return true, nil
}

// runPath is the document for a holdout's run in slot n: the task, the
// holdout's hash, and n, so two runs can't take one slot.
func runPath(task, holdout string, n int) string {
	return "holdoutRuns/" + task + "-" + holdout[:16] + "-" + strconv.Itoa(n)
}

// maxBody is the most a verdict's JSON or a holdout's report may take on
// its document.
const maxBody = 256 << 10

// verdictFields puts the verdict's gates, commits, runner and JSON on its
// document.
func verdictFields(doc map[string]any, v *problems.Verdict) error {
	checks := make([]any, 0, len(v.Gates))
	for _, g := range v.Gates {
		c := map[string]any{"name": g.Name, "passed": g.Passed}
		if g.Detail != "" {
			c["detail"] = g.Detail
		}
		checks = append(checks, c)
	}
	doc["checks"] = checks
	for k, s := range map[string]string{"base": v.Base, "head": v.Head, "patch": v.Patch.SHA256} {
		if s != "" {
			doc[k] = s
		}
	}
	runner := map[string]any{"kind": v.Runner.Kind}
	for k, s := range map[string]string{"image": v.Runner.Image, "go": v.Runner.Go, "node": v.Runner.Node} {
		if s != "" {
			runner[k] = s
		}
	}
	doc["runner"] = runner
	body, err := compactJSON(v, maxBody)
	if err != nil {
		return err
	}
	doc["body"] = body
	return nil
}

// compactJSON is v as JSON in at most limit bytes: as it is when it fits,
// then with only the tests that didn't pass, then with their output cut,
// then with no tests at all, and last without the places to read first.
func compactJSON(v any, limit int) (string, error) {
	b, err := json.Marshal(v)
	if err != nil || len(b) <= limit {
		return string(b), err
	}
	var lists []*[]problems.TestResult
	var verdict *problems.Verdict
	switch x := v.(type) {
	case *problems.Verdict:
		c := *x
		v, verdict, lists = &c, &c, []*[]problems.TestResult{&c.Tests, &c.Others, &c.Rerun}
	case *problems.HoldoutReport:
		c := *x
		v, lists = &c, []*[]problems.TestResult{&c.Tests}
	default:
		return "", fmt.Errorf("%T is %d bytes of JSON, over %d", v, len(b), limit)
	}
	for step := range 4 {
		for _, tests := range lists {
			switch step {
			case 0:
				var failed []problems.TestResult
				for _, t := range *tests {
					if t.Result != "pass" {
						failed = append(failed, t)
					}
				}
				*tests = failed
			case 1:
				cut := make([]problems.TestResult, len(*tests))
				for i, t := range *tests {
					if len(t.Output) > 2<<10 {
						t.Output = t.Output[:2<<10] + "\n[cut]"
					}
					cut[i] = t
				}
				*tests = cut
			case 2:
				*tests = nil
			}
		}
		switch {
		case verdict != nil && step == 2:
			verdict.Skipped = nil
		case verdict != nil && step == 3:
			verdict.ReadFirst = nil
		}
		if b, err = json.Marshal(v); err != nil || len(b) <= limit {
			return string(b), err
		}
	}
	return "", fmt.Errorf("%T is %d bytes of JSON without its tests, over %d", v, len(b), limit)
}

// LoadSpec writes a spec and its locked tests into a new directory dir, as
// they sit beside each other, and loads it. files are the tests' sources
// by name, as a spec's document or desk_review_next gives them.
func LoadSpec(dir, body string, files any) (problems.Loaded, error) {
	file, err := writeFiles(dir, desk.SpecFile, body, files)
	if err != nil {
		return problems.Loaded{}, err
	}
	spec, err := problems.Load(file)
	if err != nil {
		return problems.Loaded{}, fmt.Errorf("it doesn't load: %w", err)
	}
	return spec, nil
}

// writeFiles writes a spec's or holdout's file and its sources into a new
// directory dir, as they sit beside each other, and returns the file's
// path. A source whose name would land outside dir, or on the file
// itself, is refused.
func writeFiles(dir, name, body string, sources any) (string, error) {
	files := map[string]string{}
	switch m := sources.(type) {
	case nil:
	case map[string]string:
		maps.Copy(files, m)
	case map[string]any:
		for k, v := range m {
			s, ok := v.(string)
			if !ok {
				return "", fmt.Errorf("file %q isn't text", k)
			}
			files[k] = s
		}
	default:
		return "", errors.New("its files aren't a map of names to sources")
	}
	for k := range files {
		if !filepath.IsLocal(filepath.FromSlash(k)) || path.Clean(k) == name {
			return "", fmt.Errorf("file %q would land outside its directory", k)
		}
	}
	files[name] = body
	for k, s := range files {
		p := filepath.Join(dir, filepath.FromSlash(k))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			return "", err
		}
		if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
			return "", err
		}
	}
	return filepath.Join(dir, name), nil
}

func (w *Worker) due(p string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	r, ok := w.later[p]
	return !ok || !w.now().Before(r.at)
}

// failed puts the hand-in off: a minute, then twice as long after each
// failure, up to an hour. It returns how many times it has failed.
func (w *Worker) failed(p string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.later == nil {
		w.later = map[string]retry{}
	}
	r := w.later[p]
	r.failures++
	wait := w.Retry
	if wait <= 0 {
		wait = time.Minute
	}
	for i := 1; i < r.failures && wait < time.Hour; i++ {
		wait *= 2
	}
	r.at = w.now().Add(min(wait, time.Hour))
	w.later[p] = r
	return r.failures
}

func (w *Worker) done(p string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.later, p)
}

func (w *Worker) now() time.Time {
	if w.Now != nil {
		return w.Now()
	}
	return time.Now()
}

func (w *Worker) log() *slog.Logger {
	if w.Log != nil {
		return w.Log
	}
	return slog.Default()
}

func str(m map[string]any, k string) string {
	s, _ := m[k].(string)
	return s
}

func sha(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}
