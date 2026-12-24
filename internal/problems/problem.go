package problems

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"sigs.k8s.io/yaml"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
)

// KindProblem is the kind of a problem file.
const KindProblem = "Problem"

// ProblemFile is the name of the file that describes a problem, in its
// directory: TasksDir/<problem>/problem.yaml, beside its tasks'.
const ProblemFile = "problem.yaml"

// Who may read a problem.
const (
	VisibilityMembers = "members"
	VisibilityPublic  = "public"
)

// Limits on a problem file. All but the first two are its contract's.
const (
	MaxProblemBytes  = 64 << 10
	MaxDescription   = 4000
	MaxRepositoryURL = 200
	MaxMaxLeases     = 50
	MaxMaxAttempts   = 100
	MaxBudget        = 1_000_000_000_000
	MaxLockAfter     = 10
)

// ErrProblem marks a problem file that the desk can't take.
var ErrProblem = errors.New("problem file")

// Problem is a shared problem as its repository describes it. The file
// names no person: whoever opens the problem owns it.
type Problem struct {
	v1alpha1.TypeMeta `json:",inline"`
	Metadata          v1alpha1.ObjectMeta `json:"metadata"`
	Spec              ProblemSpec         `json:"spec"`
}

// ProblemSpec is the body of a problem file.
type ProblemSpec struct {
	// Title is the problem in a few words.
	Title string `json:"title"`
	// Description says what the problem is about.
	Description string `json:"description,omitempty"`
	// Repository is the https address of the repository its hand-ins are
	// pull requests on. It never changes once the problem is open.
	Repository string `json:"repository,omitempty"`
	// Visibility is who may read the problem: its members, the default, or
	// anyone with "public".
	Visibility string `json:"visibility,omitempty"`
	// HouseAgents are the agents that work on the problem as themselves, by
	// the names the Auth API gives them.
	HouseAgents []string `json:"houseAgents,omitempty"`
	// MaxLeases is how many tasks one person may hold at once, 5 if unset.
	MaxLeases *int64 `json:"maxLeases,omitempty"`
	// MaxAttempts is how many attempts a locked spec gets before its task
	// needs a person, 5 if unset.
	MaxAttempts *int64 `json:"maxAttempts,omitempty"`
	// Budget is the tokens the problem's attempts may spend, by their
	// holders' own counts. Unset, there is no limit, so 0 is refused.
	Budget *int64 `json:"budget,omitempty"`
	// LockAfterAttacks lets the problem's rules lock its tests without a
	// person: once an attack finds nothing that gets past them, or after this
	// many attacks, whatever they find. Unset, a person locks.
	LockAfterAttacks *int64 `json:"lockAfterAttacks,omitempty"`
}

var (
	repositoryRE = regexp.MustCompile(`^https://[A-Za-z0-9.-]+(:[0-9]+)?(/[A-Za-z0-9._-]+)+$`)
	agentRE      = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9._:-]*[A-Za-z0-9])?$`)
)

// LoadProblem reads the problem file of a problem of the repository at
// repo, and checks that it names the same problem as its directory.
func LoadProblem(repo, problem string) (Problem, []byte, error) {
	if len(problem) > 63 || !nameRE.MatchString(problem) {
		return Problem{}, nil, fmt.Errorf("%w: %q is not a problem's name: want lowercase letters, digits and dashes", ErrProblem, problem)
	}
	file := filepath.Join(repo, TasksDir, problem, ProblemFile)
	b, err := os.ReadFile(file)
	if err != nil {
		return Problem{}, nil, err
	}
	p, err := ParseProblem(file, b)
	if err != nil {
		return Problem{}, nil, err
	}
	if p.Metadata.Name != problem {
		return Problem{}, nil, fmt.Errorf("%w %s: names problem %q, but its directory says %q", ErrProblem, file, p.Metadata.Name, problem)
	}
	return p, b, nil
}

// ParseProblem validates a problem file; file names it. Unknown fields are
// errors, so a typo can't quietly drop a limit.
func ParseProblem(file string, b []byte) (Problem, error) {
	var p Problem
	err := storable(string(b), MaxProblemBytes)
	if err == nil {
		err = yaml.UnmarshalStrict(b, &p)
	}
	if err == nil {
		err = p.validate()
	}
	if err != nil {
		return Problem{}, fmt.Errorf("%w %s: %w", ErrProblem, file, err)
	}
	if p.Spec.Visibility == "" {
		p.Spec.Visibility = VisibilityMembers
	}
	return p, nil
}

func (p Problem) validate() error {
	s := p.Spec
	switch {
	case p.APIVersion != APIVersion || p.Kind != KindProblem:
		return fmt.Errorf("want apiVersion %s and kind %s, have %q and %q", APIVersion, KindProblem, p.APIVersion, p.Kind)
	case len(p.Metadata.Name) > 63 || !nameRE.MatchString(p.Metadata.Name):
		return fmt.Errorf("metadata.name %q must be lowercase letters, digits and dashes", p.Metadata.Name)
	case s.Title == "":
		return errors.New("spec.title is required: the problem in a few words")
	case utf8.RuneCountInString(s.Description) > MaxDescription:
		return fmt.Errorf("spec.description is %d characters: keep it to %d", utf8.RuneCountInString(s.Description), MaxDescription)
	case s.Repository != "" && (len(s.Repository) > MaxRepositoryURL || !repositoryRE.MatchString(s.Repository)):
		return fmt.Errorf("spec.repository %q must be the repository's https address, such as https://github.com/acme/app", s.Repository)
	case !slices.Contains([]string{"", VisibilityMembers, VisibilityPublic}, s.Visibility):
		return fmt.Errorf("spec.visibility %q must be %s or %s", s.Visibility, VisibilityMembers, VisibilityPublic)
	}
	for _, l := range []struct {
		field string
		n     *int64
		max   int64
	}{{"maxLeases", s.MaxLeases, MaxMaxLeases}, {"maxAttempts", s.MaxAttempts, MaxMaxAttempts}, {"budget", s.Budget, MaxBudget},
		{"lockAfterAttacks", s.LockAfterAttacks, MaxLockAfter}} {
		if l.n != nil && (*l.n < 1 || *l.n > l.max) {
			return fmt.Errorf("spec.%s is %d: want 1 to %d, or leave it out", l.field, *l.n, l.max)
		}
	}
	if err := checkTitle(s.Title); err != nil {
		return err
	}
	for i, a := range s.HouseAgents {
		if len(a) > 128 || !agentRE.MatchString(a) {
			return fmt.Errorf("spec.houseAgents: %q is not an agent's name", a)
		}
		if slices.Contains(s.HouseAgents[:i], a) {
			return fmt.Errorf("spec.houseAgents names %s twice", a)
		}
	}
	return nil
}

// checkTitle checks the title of a problem or a task.
func checkTitle(title string) error {
	if n := utf8.RuneCountInString(title); n > MaxTitle {
		return fmt.Errorf("spec.title is %d characters: keep it to %d", n, MaxTitle)
	}
	if title != strings.TrimSpace(title) || strings.ContainsFunc(title, unicode.IsControl) {
		return fmt.Errorf("spec.title %q must be one line, with no spaces around it", title)
	}
	return nil
}
