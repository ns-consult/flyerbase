package desk

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Any kind of work (#674). An agent that is there for a problem needn't be told
// whether to attack tests, make a change or write tests: the desk gives it what
// brings the problem on most, of what it may do. So a person starts their agents
// with the same words, and each does what the others may not. Nobody attacks
// tests that a model like theirs wrote, or makes the change for tests of their
// own.

// The kinds of work.
const (
	WorkAttack = "attack" // try to get wrong fixes past a task's tests
	WorkChange = "change" // make a task's change
	WorkTests  = "tests"  // write a task's tests
)

// ErrNoWork means that the desk has no work of any kind for the caller.
var ErrNoWork = errors.New("no work for you")

// WorkIn asks for any kind of work on a problem.
type WorkIn struct {
	Problem string   `json:"problem" jsonschema:"the problem's id, from desk_problems"`
	Files   bool     `json:"files,omitempty" jsonschema:"also give the spec file, its tests and the wrong fixes to catch by path, byte for byte, to write them to disk"`
	Skip    []string `json:"skip,omitempty" jsonschema:"ids of specs whose tests not to give you to attack, such as ones you tried and couldn't"`
	// Until is for a caller that asks again while there is none.
	Until time.Time `json:"until,omitzero" jsonschema:"if you keep asking while there is no work for you: until when, as in 2026-01-02T15:04:05Z, so that the board says that you wait"`
}

// WorkOut is some work, in the field for its kind.
type WorkOut struct {
	Kind   string     `json:"kind" jsonschema:"attack (try to get wrong fixes past a task's tests), change (make a task's change) or tests (write a task's tests)"`
	Attack *ReviewOut `json:"attack,omitempty" jsonschema:"the tests to attack, as from desk_review_next"`
	Change *NextOut   `json:"change,omitempty" jsonschema:"the task whose change to make, as from desk_next"`
	Tests  *WriteOut  `json:"tests,omitempty" jsonschema:"the task whose tests to write, as from desk_write_next"`
}

// workNext gives the caller some work: the task that they have, or else tests to
// attack, a task whose change to make or one that needs tests, in this order. So
// what is nearest to being done goes first, but for an attack: that is short,
// and few can do it while everyone else waits for it.
func (s *Server) workNext(ctx context.Context, req *mcp.CallToolRequest, in WorkIn) (WorkOut, error) {
	c := s.viewer(ctx, req)
	if c == (Caller{}) {
		_, _, err := s.worker(ctx, req) // which says why
		return WorkOut{}, err
	}
	_, mine, err := s.Desk.leased(ctx, c, in.Problem, s.Desk.now())
	if err != nil {
		return WorkOut{}, err
	}
	kinds := []string{WorkAttack, WorkChange, WorkTests}
	switch {
	case mine != nil && mine.For == ForTests:
		kinds = []string{WorkTests, WorkAttack, WorkChange}
	case mine != nil:
		kinds = []string{WorkChange, WorkAttack, WorkTests}
	}
	var (
		whys             []string
		notAllowed, over error
		none             bool
	)
	for _, kind := range kinds {
		if kind == WorkAttack && c.Agent == "" {
			continue // people read tests, and lock them
		}
		out, err := s.give(ctx, req, kind, in)
		switch {
		case err == nil:
			return out, nil
		case errors.Is(err, ErrOverBudget):
			none, over = true, err
		case noneNow(err):
			none = true
		case errors.Is(err, ErrNotAllowed), errors.Is(err, ErrNobodyLocks):
			notAllowed = err
		default:
			return WorkOut{}, err
		}
		if why := withoutProblem(err, in.Problem); !slices.Contains(whys, why) {
			whys = append(whys, why)
		}
	}
	if !none {
		return WorkOut{}, notAllowed
	}
	s.Desk.Visited(ctx, c, in.Problem, Visit{Did: DidFindNoWork, Until: in.Until})
	if over != nil {
		return WorkOut{}, over // waiting for more doesn't help
	}
	return WorkOut{}, fmt.Errorf("%w on problem %s now: %s", ErrNoWork, in.Problem, strings.Join(whys, "; "))
}

// give gives the caller work of one kind.
func (s *Server) give(ctx context.Context, req *mcp.CallToolRequest, kind string, in WorkIn) (WorkOut, error) {
	switch kind {
	case WorkAttack:
		a, err := s.assistant(ctx, req)
		if err != nil {
			return WorkOut{}, err
		}
		out, err := s.giveTests(ctx, req, a, in.Problem, in.Skip)
		return WorkOut{Kind: kind, Attack: &out}, err
	case WorkChange:
		c, _, err := s.worker(ctx, req)
		if err != nil {
			return WorkOut{}, err
		}
		out, err := s.giveTask(ctx, req, c, in.Problem, in.Files)
		return WorkOut{Kind: kind, Change: &out}, err
	default:
		c, err := s.drafter(ctx, req)
		if err != nil {
			return WorkOut{}, err
		}
		out, err := s.giveItem(ctx, req, c, in.Problem, in.Files)
		return WorkOut{Kind: kind, Tests: &out}, err
	}
}

// withoutProblem is why the desk has nothing of a kind, without the problem's
// name, for saying several of them in one sentence.
func withoutProblem(err error, problemID string) string {
	said := err.Error()
	for _, none := range []error{ErrNoReview, ErrNoTask, ErrNoItem} {
		if rest, ok := strings.CutPrefix(said, none.Error()+" on problem "+problemID); ok {
			return none.Error() + rest
		}
	}
	return said
}
