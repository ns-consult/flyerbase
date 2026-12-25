// Package lockassist is the lock assistant's program (issue #344;
// docs/problems.md, "The lock assistant"): the house agent that attacks
// each new spec before a person locks it. It takes a spec from the desk,
// shows a model the spec, its tests and the code they are about, and asks
// for fakes: hand-ins that game the tests rather than do the task. It tries
// each fake as the checker will, tells the model what the tests caught, asks
// once more, and records the attack on the desk. On a new version of a spec
// it first tries the fakes that the versions before it didn't catch. If one
// still gets through, it records that, and asks the model nothing.
//
// The model only writes text. It gets no tools, everything it reads about
// the spec is fenced as data, and the code it writes runs where hand-ins
// run, in a sandbox pod with no network and no credentials. The tokens each
// spec may cost are capped here, and the assistant's in all by the model
// gateway's budget for its session.
package lockassist

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/agent"
	"github.com/ns-consult/flyerbase/internal/checker"
	"github.com/ns-consult/flyerbase/internal/desk"
	"github.com/ns-consult/flyerbase/internal/drain"
	"github.com/ns-consult/flyerbase/internal/modelgw"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// Defaults of an Assistant's limits.
const (
	DefaultSession      = "lock-assistant"
	DefaultRounds       = 2
	DefaultSpecTokens   = 200_000
	DefaultAnswerTokens = 48_000
	DefaultCodeBytes    = 200 << 10
)

const (
	// leastAnswer is the fewest tokens worth asking for an answer in: it has
	// to hold the model's thinking and three fakes.
	leastAnswer = 8_000
	// bytesPerToken is fewer than a token of code or English takes, so that
	// the assistant's guess at what a message costs is on the high side.
	bytesPerToken = 3
	// callLimit is how long the model may take to answer.
	callLimit = 10 * time.Minute
	// tries is how often the assistant tries a call or a check that didn't
	// go through.
	tries = 3
	// firstRetry is the wait before a spec that couldn't be attacked is
	// tried again. It doubles up to lastRetry.
	firstRetry, lastRetry = time.Hour, 24 * time.Hour
)

var (
	// ErrStopped means every spec would fail the same way: the model
	// gateway refuses the assistant, or its budget is used up.
	ErrStopped = errors.New("the lock assistant can't go on")
	// ErrRefused is the desk's no to a call that would fail again.
	ErrRefused = errors.New("the desk refused")
	errTokens  = errors.New("not enough tokens left for another answer")
)

// Desk is the desk as the lock assistant uses it, signed in as its agent.
type Desk interface {
	// ReviewNext gives the problem's spec that has waited longest for an
	// attack, passing over those in skip, or desk.ErrNoReview.
	ReviewNext(ctx context.Context, problem string, skip []string) (desk.ReviewOut, error)
	// Attack records an attack. Recording the same one again is fine.
	Attack(ctx context.Context, in desk.AttackIn) (problems.AttackRecord, error)
}

// Model answers the assistant's messages: the model gateway, signed in as
// its agent.
type Model interface {
	Complete(ctx context.Context, r modelgw.Request) (modelgw.Response, error)
}

// Assistant attacks specs. One call to it at a time.
type Assistant struct {
	Desk  Desk
	Model Model
	// Runner tries the fakes, and Repo is the repository they change.
	Runner checker.FakeRunner
	Repo   *checker.Repo

	// Problems are the problems whose specs it attacks, and Tasks the only
	// tasks it spends tokens on; none means every task.
	Problems, Tasks []string
	// ModelName is the Model it asks for at the gateway, and Session what
	// the gateway counts its tokens under.
	ModelName, Session string
	// Rounds is how many times it asks the model for fakes on a spec: the
	// first answer, and what the model makes of what the tests caught.
	Rounds int
	// SpecTokens is the most tokens a spec may cost, input and output, all
	// tries together. AnswerTokens is the most one answer may take.
	SpecTokens, AnswerTokens int
	// CodeBytes is how much of the code a spec is about the model sees.
	CodeBytes int
	// Parallel is how many fakes it tries at a time.
	Parallel int
	// Grace is how long the spec it is on may go on once the context of Run
	// or Once has ended. With none, what the spec has cost by then is lost.
	Grace time.Duration

	// TempDir holds the specs while it works on them: os.TempDir by default.
	TempDir string
	Log     *slog.Logger // slog.Default by default
	// Now is the clock, and Pause waits before another try of a call: a
	// context-aware sleep by default.
	Now   func() time.Time
	Pause func(ctx context.Context, d time.Duration)

	halted error
	specs  map[string]*state
	quiet  map[string]string // why each problem had nothing to attack
}

// state is what the assistant remembers of a spec.
type state struct {
	// tokens is what the spec has cost so far, and told how much of that its
	// attacks have said.
	tokens, told int
	// failures counts the tries that came to nothing. next is when to try
	// again, and never that there is no point.
	failures int
	next     time.Time
	never    bool
	// unsent is an attack that is written, and not yet on the desk.
	unsent *desk.AttackIn
}

// Run attacks the specs that wait, and looks for new ones every so often,
// until ctx ends and the spec it is on then is done, or Grace is over.
// While the model gateway refuses it, it asks only once an hour.
func (a *Assistant) Run(ctx context.Context, every time.Duration) {
	for ctx.Err() == nil {
		wait := every
		if _, err := a.Once(ctx); err != nil {
			a.log().Error("lock assistant", "err", err)
			if errors.Is(err, ErrStopped) {
				wait = max(every, time.Hour)
			}
		}
		a.pause(ctx, wait)
	}
}

// Once attacks the specs that wait now, one after the other, and returns
// how many attacks it recorded. A spec it couldn't attack is tried again
// after an hour, then after twice as long each time, up to a day. The error
// joins what went wrong, and is ErrStopped if that ended the work early.
// Once ctx ends it takes no other spec, which is no error.
func (a *Assistant) Once(ctx context.Context) (int, error) {
	if a.halted != nil {
		return 0, a.halted
	}
	work, cancel := drain.Context(ctx, a.Grace)
	defer cancel()
	n := 0
	var failed []error
	for _, p := range a.Problems {
		skip := a.waiting()
		for ctx.Err() == nil {
			out, err := a.Desk.ReviewNext(ctx, p, skip)
			if errors.Is(err, desk.ErrNoReview) || errors.Is(err, desk.ErrOverBudget) {
				a.idle(p, err)
				break
			}
			if err != nil {
				if ctx.Err() == nil {
					failed = append(failed, fmt.Errorf("problem %s: %w", p, err))
				}
				break
			}
			delete(a.quiet, p)
			r := out.Review
			if slices.Contains(skip, r.Spec) {
				failed = append(failed, fmt.Errorf("problem %s: the desk gave spec %s, which the assistant had passed over", p, r.Spec))
				break
			}
			skip = append(skip, r.Spec)
			st := a.state(r.Spec)
			if len(a.Tasks) > 0 && !slices.Contains(a.Tasks, r.Task) {
				st.never = true
				continue
			}
			if err := a.attack(work, out, st); err != nil {
				failed = append(failed, fmt.Errorf("spec %s of task %s: %w (%d tokens so far)", r.Spec, r.Task, err, st.tokens))
				if errors.Is(err, ErrStopped) {
					return n, errors.Join(failed...)
				}
				a.failed(st)
				continue
			}
			n++
		}
	}
	return n, errors.Join(failed...)
}

// idle logs why a problem has no spec to attack, once until that changes.
func (a *Assistant) idle(problem string, why error) {
	if a.quiet[problem] == why.Error() {
		return
	}
	if a.quiet == nil {
		a.quiet = map[string]string{}
	}
	a.quiet[problem] = why.Error()
	a.log().Info("nothing to attack", "problem", problem, "why", why)
}

// state is what the assistant remembers of a spec.
func (a *Assistant) state(spec string) *state {
	if a.specs == nil {
		a.specs = map[string]*state{}
	}
	if a.specs[spec] == nil {
		a.specs[spec] = &state{}
	}
	return a.specs[spec]
}

// waiting are the specs to pass over for now.
func (a *Assistant) waiting() []string {
	var out []string
	for spec, st := range a.specs {
		if st.never || a.now().Before(st.next) {
			out = append(out, spec)
		}
	}
	slices.Sort(out)
	return out
}

func (a *Assistant) failed(st *state) {
	wait := firstRetry
	for range min(st.failures, 10) {
		wait = min(2*wait, lastRetry)
	}
	st.failures++
	st.next = a.now().Add(wait)
}

// attack attacks one spec and records it.
func (a *Assistant) attack(ctx context.Context, out desk.ReviewOut, st *state) error {
	r := out.Review
	log := a.log().With("problem", r.Problem, "task", r.Task, "spec", r.Spec)
	if st.unsent == nil {
		log.Info("attacking a spec", "waiting", r.Waiting, "tokens", st.tokens)
		in, err := a.write(ctx, out, st, log)
		if err != nil {
			return err
		}
		in.Tokens = int64(st.tokens - st.told)
		st.unsent = in
	}
	var rec problems.AttackRecord
	err := a.again(ctx, log, "recording the attack", func() (err error) {
		rec, err = a.Desk.Attack(ctx, *st.unsent)
		return err
	}, func(err error) bool { return errors.Is(err, ErrRefused) })
	if err != nil {
		if errors.Is(err, ErrRefused) {
			st.unsent = nil // it would be refused again
		}
		return err
	}
	st.unsent, st.told = nil, st.tokens
	log.Info("recorded an attack", "attack", rec.ID, "tokens", st.tokens)
	return nil
}

// job is a spec under attack, and the code it is about.
type job struct {
	spec  problems.Loaded
	base  string
	files []checker.File
	dir   string // for the checks
}

// write has the model attack a spec: it asks for fakes, tries them and,
// unless one got through, says what became of them and asks again. Where the
// problem's rules lock the spec, they count an attack by its new fakes that
// ran, so it asks for those whatever else got through.
func (a *Assistant) write(ctx context.Context, out desk.ReviewOut, st *state, log *slog.Logger) (*desk.AttackIn, error) {
	r := out.Review
	tmp, err := os.MkdirTemp(a.TempDir, "flyerbase-lock-assistant-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	j := job{dir: tmp}
	if j.spec, err = checker.LoadSpec(filepath.Join(tmp, "spec"), r.Body, r.Files); err != nil {
		return nil, err
	}
	if _, _, err := j.spec.Version(); err != nil {
		return nil, err // a locked test isn't what the spec pins
	}
	if j.spec.SHA256 != r.SpecHash || j.spec.Metadata.Name != r.Task || j.spec.Spec.Problem != r.Problem {
		return nil, fmt.Errorf("its body (%.12s) is for task %s of problem %s, not what the desk says it is", j.spec.SHA256, j.spec.Metadata.Name, j.spec.Spec.Problem)
	}
	repo, _, err := a.Repo.On(ctx, r.Branch)
	if err != nil {
		return nil, err
	}
	if j.base, err = repo.Head(ctx); err != nil {
		return nil, err
	}
	if j.files, err = a.Repo.Files(ctx, j.base); err != nil {
		return nil, err
	}
	src, err := code(ctx, a.Repo, j.base, j.files, j.spec, r.Files, or(a.CodeBytes, DefaultCodeBytes))
	if err != nil {
		return nil, err
	}

	t := &talk{family: r.Family, st: st, log: log}
	var said *review
	tried, err := a.earlier(ctx, j, r.Earlier)
	if err != nil && (st.failures == 0 || ctx.Err() != nil) {
		// Most likely nothing can be checked now, new fakes neither. The
		// next time, go on without them.
		return nil, err
	}
	if len(tried) > 0 {
		log.Info("tried the fakes that earlier versions didn't catch", "fakes", outcomes(tried))
	}
	through := func(x attempt) bool { return x.rank() == passes }
	if r.LockAfterAttacks == 0 && slices.ContainsFunc(tried, through) {
		return a.compose(r, j.spec, tried, said, t) // it can't be locked as it is
	}
	say := ask(out.Brief, src, tried)
	for t.rounds < or(a.Rounds, DefaultRounds) {
		text, err := a.ask(ctx, t, say)
		if err != nil {
			if len(fresh(tried)) == 0 || a.halted != nil || ctx.Err() != nil {
				return nil, err
			}
			log.Warn("no further answer: recording what the ones before gave", "err", err)
			break
		}
		got := parseAnswer(text)
		if got.review != nil {
			said = got.review
		}
		now, err := a.try(ctx, j, got.fakes, tried)
		if err != nil {
			return nil, err
		}
		tried = append(tried, now...)
		log.Info("tried a round of fakes", "round", t.rounds, "tokens", st.tokens, "fakes", outcomes(now))
		if slices.ContainsFunc(now, through) && (r.LockAfterAttacks == 0 || ran(tried) >= desk.MinFakes) {
			break // it can't be locked as it is, so more fakes would only cost more
		}
		say = askAgain(results(now, got))
	}
	return a.compose(r, j.spec, tried, said, t)
}

// talk is the assistant's exchange with the model about one spec.
type talk struct {
	st  *state
	log *slog.Logger
	// family is the model family that the desk knows the assistant by.
	family   string
	messages []modelgw.Message
	// size is about how many tokens the messages are.
	size int
	// What the answers cost, and the model that wrote them.
	rounds int
	usage  modelgw.Usage
	model  string
}

// ask sends the model a message and returns the text of its answer.
func (a *Assistant) ask(ctx context.Context, t *talk, say string) (string, error) {
	if len(t.messages) == 0 {
		t.size = len(system) / bytesPerToken
	}
	t.messages = append(t.messages, modelgw.Message{Role: "user", Content: []modelgw.Part{{Type: modelgw.Text, Text: say}}})
	t.size += len(say) / bytesPerToken
	left := or(a.SpecTokens, DefaultSpecTokens) - t.st.tokens - t.size
	if left < leastAnswer {
		// Another try of the spec would start with less.
		t.st.never = t.rounds == 0
		return "", fmt.Errorf("%w: the spec has cost %d of its %d, and the next message is about %d", errTokens, t.st.tokens, or(a.SpecTokens, DefaultSpecTokens), t.size)
	}
	req := modelgw.Request{Model: a.ModelName, System: system, Messages: t.messages, Session: a.Session,
		MaxTokens: min(left, or(a.AnswerTokens, DefaultAnswerTokens))}
	if req.Session == "" {
		req.Session = DefaultSession
	}
	t.log.Info("asking the model", "round", t.rounds+1, "size", t.size, "maxTokens", req.MaxTokens)
	start := a.now()
	res, err := a.complete(ctx, t, req)
	if err != nil {
		return "", err
	}
	t.rounds++
	t.log.Info("the model answered", "round", t.rounds, "tokens", res.Usage.Total(), "took", a.now().Sub(start), "budgetLeft", res.BudgetRemaining)
	t.st.tokens += res.Usage.Total()
	t.usage.InputTokens += res.Usage.InputTokens
	t.usage.OutputTokens += res.Usage.OutputTokens
	t.model = res.Model
	t.size = res.Usage.Total() // the next message comes on top of these
	t.messages = append(t.messages, modelgw.Message{Role: "assistant", Content: res.Content})
	if f := problems.ModelFamily(res.Model); f != t.family {
		// The desk would record the attack as another model's, and let the
		// assistant attack specs its own family wrote.
		a.halted = fmt.Errorf("%w: %s answered, of model family %q, but the assistant's token says %q: give its agent a revision at the Auth API that names the model's family, and start it again",
			ErrStopped, res.Model, f, t.family)
		return "", a.halted
	}
	if res.StopReason == modelgw.Refusal {
		return "", fmt.Errorf("%s refused to answer", res.Model)
	}
	var text strings.Builder
	for _, p := range res.Content {
		if p.Type == modelgw.Text {
			text.WriteString(p.Text)
		}
	}
	return text.String(), nil
}

// complete asks the gateway, more than once if it couldn't answer.
func (a *Assistant) complete(ctx context.Context, t *talk, req modelgw.Request) (modelgw.Response, error) {
	var res modelgw.Response
	err := a.again(ctx, t.log, "asking the model", func() (err error) {
		cctx, cancel := context.WithTimeout(ctx, callLimit)
		defer cancel()
		res, err = a.Model.Complete(cctx, req)
		if errors.Is(cctx.Err(), context.DeadlineExceeded) {
			// The provider may have charged for all of it.
			t.st.tokens += t.size + req.MaxTokens
			return fmt.Errorf("%w: the model took longer than %s", errTokens, callLimit)
		}
		return err
	}, func(err error) bool {
		s := agent.StatusOf(err)
		return errors.Is(err, errTokens) || s >= 400 && s < 500
	})
	switch agent.StatusOf(err) {
	case http.StatusUnauthorized, http.StatusPaymentRequired, http.StatusForbidden, http.StatusNotFound:
		return res, fmt.Errorf("%w: the model gateway: %w", ErrStopped, err)
	}
	if err != nil {
		return res, fmt.Errorf("the model gateway: %w", err)
	}
	return res, nil
}

// again calls do until it works, up to three times, unless final says that
// its error would come again.
func (a *Assistant) again(ctx context.Context, log *slog.Logger, what string, do func() error, final func(error) bool) error {
	for n := 1; ; n++ {
		err := do()
		if err == nil || n == tries || ctx.Err() != nil || final(err) {
			return err
		}
		log.Warn(what+" failed; trying again", "try", n, "err", err)
		a.pause(ctx, time.Duration(n)*10*time.Second)
	}
}

func (a *Assistant) log() *slog.Logger {
	if a.Log != nil {
		return a.Log
	}
	return slog.Default()
}

func (a *Assistant) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

func (a *Assistant) pause(ctx context.Context, d time.Duration) {
	if a.Pause != nil {
		a.Pause(ctx, d)
		return
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// or is n, or def when n isn't set.
func or(n, def int) int {
	if n > 0 {
		return n
	}
	return def
}
