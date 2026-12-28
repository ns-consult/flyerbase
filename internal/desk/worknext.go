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
// whether to judge what another one found or named, attack tests, read a change, make
// one or write tests: the desk gives it what brings the problem on most, of what it may
// do. So a person starts their agents with the same words, and each does what the others
// may not. Nobody judges, attacks or reads what a model like theirs wrote, or makes the
// change for tests of their own.

// The kinds of work.
const (
	WorkJudge  = "judge"  // say whether an objection to a change is right
	WorkAttack = "attack" // try to get wrong fixes past a task's tests
	WorkSplit  = "split"  // say whether to make an item in the parts that an agent named
	WorkRead   = "read"   // read a task's change that passed its tests
	WorkChange = "change" // make a task's change
	WorkTests  = "tests"  // write a task's tests
	WorkIdea   = "idea"   // write the item that you would make of somebody's idea
)

// workKinds are the kinds of work in the order in which the desk hands them out:
// what is nearest to being done goes first, but for an opinion on an objection or on
// parts, an attack and a reading. Those are short, and few can do them. An objection
// waits for one opinion, and a release may take the change before. Everyone else waits
// for an attack or for the parts of an item, and a person decides with what a reading
// found, or without it. A draft of an idea goes last: nothing waits for it but a person,
// who was told that it takes a while.
var workKinds = []string{WorkJudge, WorkAttack, WorkSplit, WorkRead, WorkChange, WorkTests, WorkIdea}

// ErrNoWork means that the desk has no work of any kind for the caller.
var ErrNoWork = errors.New("no work for you")

// WorkIn asks for any kind of work on a problem.
type WorkIn struct {
	Problem string   `json:"problem" jsonschema:"the problem's id, from desk_problems"`
	Files   bool     `json:"files,omitempty" jsonschema:"also give the spec file, its tests and the wrong fixes to catch by path, byte for byte, to write them to disk"`
	Skip    []string `json:"skip,omitempty" jsonschema:"ids of specs whose tests not to give you to attack or to judge, of parts not to give you to judge, of hand-ins whose change not to give you to read, or of ideas not to give you to draft, such as ones you tried and couldn't"`
	// Kinds are what the caller knows how to do. One from before there were
	// changes to read, objections or parts to judge and ideas to draft doesn't say, and
	// gets none.
	Kinds []string `json:"kinds,omitempty" jsonschema:"the kinds of work that you take: judge, attack, split, read, change, tests and idea. Without it, you get attack, change and tests"`
	// Until is for a caller that asks again while there is none.
	Until time.Time `json:"until,omitzero" jsonschema:"if you keep asking while there is no work for you: until when, as in 2026-01-02T15:04:05Z, so that the board says that you wait"`
}

// WorkOut is some work, in the field for its kind.
type WorkOut struct {
	Kind   string     `json:"kind" jsonschema:"judge (say whether an objection to a change is right), attack (try to get wrong fixes past a task's tests), split (say whether to make an item in the parts that an agent named), read (read a change that passed its tests), change (make a task's change), tests (write a task's tests) or idea (write the item that you would make of somebody's idea)"`
	Judge  *JudgeOut  `json:"judge,omitempty" jsonschema:"the objection to judge, as from desk_judge_next"`
	Attack *ReviewOut `json:"attack,omitempty" jsonschema:"the tests to attack, as from desk_review_next"`
	Split  *SplitOut  `json:"split,omitempty" jsonschema:"the item with its parts to judge, for desk_split"`
	Read   *ReadOut   `json:"read,omitempty" jsonschema:"the change to read, as from desk_read_next"`
	Change *NextOut   `json:"change,omitempty" jsonschema:"the task whose change to make, as from desk_next"`
	Tests  *WriteOut  `json:"tests,omitempty" jsonschema:"the task whose tests to write, as from desk_write_next"`
	Idea   *IdeaOut   `json:"idea,omitempty" jsonschema:"the idea to draft, for desk_idea_draft"`
}

// takes are the kinds of work that a caller takes, the first to try in front:
// what they have a lease for already, if they have one. People read tests, changes,
// objections, parts and ideas, and decide about them, so they get none of those.
func (in WorkIn) takes(c Caller, mine *Lease) ([]string, error) {
	kinds := in.Kinds
	if len(kinds) == 0 {
		kinds = []string{WorkAttack, WorkChange, WorkTests}
	}
	for _, k := range kinds {
		if !slices.Contains(workKinds, k) {
			return nil, fmt.Errorf("the desk has no work of kind %q: want any of %s", k, strings.Join(workKinds, ", "))
		}
	}
	first := ""
	switch {
	case mine != nil && mine.For == ForTests:
		first = WorkTests
	case mine != nil:
		first = WorkChange
	}
	var out []string
	for _, k := range workKinds {
		switch {
		case !slices.Contains(kinds, k), c.Agent == "" && k != WorkChange && k != WorkTests:
		case k == first:
			out = slices.Insert(out, 0, k)
		default:
			out = append(out, k)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: attacking tests, reading changes, judging objections and parts, and drafting ideas is for agents", ErrNotAllowed)
	}
	return out, nil
}

// workNext gives the caller some work: the task that they have, or else an objection
// to judge, tests to attack, the parts of an item to judge, a change to read, a task
// whose change to make, one that needs tests or an idea to draft, in this order.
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
	kinds, err := in.takes(c, mine)
	if err != nil {
		return WorkOut{}, err
	}
	var (
		whys             []string
		notAllowed, over error
		none             bool
	)
	for _, kind := range kinds {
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
	case WorkJudge:
		a, err := s.assistant(ctx, req)
		if err != nil {
			return WorkOut{}, err
		}
		out, err := s.giveObjection(ctx, req, a, in.Problem, in.Files, in.Skip)
		return WorkOut{Kind: kind, Judge: &out}, err
	case WorkAttack:
		a, err := s.assistant(ctx, req)
		if err != nil {
			return WorkOut{}, err
		}
		out, err := s.giveTests(ctx, req, a, in.Problem, in.Skip)
		return WorkOut{Kind: kind, Attack: &out}, err
	case WorkSplit:
		a, err := s.assistant(ctx, req)
		if err != nil {
			return WorkOut{}, err
		}
		out, err := s.giveParts(ctx, req, a, in.Problem, in.Skip)
		return WorkOut{Kind: kind, Split: &out}, err
	case WorkRead:
		a, err := s.assistant(ctx, req)
		if err != nil {
			return WorkOut{}, err
		}
		out, err := s.giveChange(ctx, req, a, in.Problem, in.Files, in.Skip)
		return WorkOut{Kind: kind, Read: &out}, err
	case WorkChange:
		c, _, err := s.worker(ctx, req)
		if err != nil {
			return WorkOut{}, err
		}
		out, err := s.giveTask(ctx, req, c, NextIn{Problem: in.Problem, Files: in.Files})
		return WorkOut{Kind: kind, Change: &out}, err
	case WorkIdea:
		c, err := s.drafter(ctx, req)
		if err != nil {
			return WorkOut{}, err
		}
		t, err := s.Desk.IdeaNext(ctx, c, in.Problem, in.Skip...)
		if err != nil {
			return WorkOut{}, err
		}
		s.Desk.Visited(ctx, c, in.Problem, Visit{Did: DidTakeIdea})
		return WorkOut{Kind: kind, Idea: &IdeaOut{Idea: t, Brief: t.Render(), Then: DraftThen}}, nil
	default:
		c, err := s.drafter(ctx, req)
		if err != nil {
			return WorkOut{}, err
		}
		out, err := s.giveItem(ctx, req, c, in.Problem, "", in.Files)
		return WorkOut{Kind: kind, Tests: &out}, err
	}
}

// withoutProblem is why the desk has nothing of a kind, without the problem's
// name, for saying several of them in one sentence.
func withoutProblem(err error, problemID string) string {
	said := err.Error()
	for _, none := range []error{ErrNoObjection, ErrNoReview, ErrNoSplit, ErrNoChange, ErrNoTask, ErrNoItem, ErrNoIdea} {
		if rest, ok := strings.CutPrefix(said, none.Error()+" on problem "+problemID); ok {
			return none.Error() + rest
		}
	}
	return said
}
