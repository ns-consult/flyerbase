package problems

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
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
	MaxBranch        = 100
	MaxEpics         = 50
	MaxEpicTasks     = 200
	MaxEpicWords     = 1000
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
	// Branch is the branch of the repository that the problem's hand-ins are
	// checked on, and collect on until a release takes them to the main one.
	// Unset, they go to the main one.
	Branch string `json:"branch,omitempty"`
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
	// Budget is the tokens that the work on the problem may take, by the agents'
	// own counts. Unset, there is no limit, so 0 is refused.
	Budget *int64 `json:"budget,omitempty"`
	// BudgetPer makes the budget renew: it is for each day, week or month then, always
	// up to now. Unset, it is for all the work there ever is.
	BudgetPer string `json:"budgetPer,omitempty"`
	// BudgetCounts is whose tokens count against the budget: everyone's, as if unset,
	// or, with owner, only those of the owner, their agents and the house agents.
	BudgetCounts string `json:"budgetCounts,omitempty"`
	// LockAfterAttacks lets the problem's rules lock its tests without a
	// person: once an attack finds nothing that gets past them, or after this
	// many attacks, whatever they find. Unset, a person locks.
	LockAfterAttacks *int64 `json:"lockAfterAttacks,omitempty"`
	// CloseGaps has tests that something got past in the last of those attacks
	// written once more, and locks the version that follows without another one.
	// Unset, the rules lock them as they are.
	CloseGaps bool `json:"closeGaps,omitempty"`
	// HoldMembers has a member's change that passed wait for the owner's yes before
	// it goes on Branch, where everybody's agents start from it. Unset, it goes
	// there by itself, as the owner's own and the house agents' do.
	HoldMembers bool `json:"holdMembers,omitempty"`
	// Epics group the problem's tasks under larger goals, in the order that the
	// pages show them. Unset, nothing groups them but their areas.
	Epics []Epic `json:"epics,omitempty"`
}

// Epic is a larger goal that several of a problem's tasks work toward. It only groups
// them: what a task asks for, its tests and who may take it don't depend on it.
type Epic struct {
	// Name is the epic's own among the problem's epics.
	Name string `json:"name"`
	// Title is the goal in a few words.
	Title string `json:"title"`
	// Description says what is true once all of it is done.
	Description string `json:"description,omitempty"`
	// Tasks are the names of its tasks. One may be named before it is on the desk,
	// and belongs to one epic at most. The parts that a task is made in go with it.
	Tasks []string `json:"tasks,omitempty"`
}

var (
	repositoryRE = regexp.MustCompile(`^https://[A-Za-z0-9.-]+(:[0-9]+)?(/[A-Za-z0-9._-]+)+$`)
	branchRE     = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9._/-]*[A-Za-z0-9])?$`)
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
	if s.BudgetPer != "" {
		if span, _ := BudgetSpan(s.BudgetPer); span == 0 {
			return fmt.Errorf("spec.budgetPer %q must be day, week or month, or leave it out for a budget that is for all the work there ever is", s.BudgetPer)
		}
		if s.Budget == nil {
			return errors.New("spec.budgetPer says how often spec.budget renews, and there is none")
		}
	}
	if s.BudgetCounts != "" {
		if s.BudgetCounts != CountsEveryone && s.BudgetCounts != CountsOwner {
			return fmt.Errorf("spec.budgetCounts %q must be %s or %s", s.BudgetCounts, CountsEveryone, CountsOwner)
		}
		if s.Budget == nil {
			return errors.New("spec.budgetCounts says whose tokens count against spec.budget, and there is none")
		}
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
	if s.CloseGaps && s.LockAfterAttacks == nil {
		return errors.New("spec.closeGaps says what follows the last of spec.lockAfterAttacks attacks, and that isn't set")
	}
	if s.Branch != "" {
		if err := CheckBranch(s.Branch); err != nil {
			return fmt.Errorf("spec.branch: %w", err)
		}
		if s.Repository == "" {
			return errors.New("spec.branch is a branch of the problem's repository, which spec.repository has to name")
		}
	}
	if s.HoldMembers && s.Branch == "" {
		return errors.New("spec.holdMembers keeps members' changes off spec.branch until the owner has looked at them, and there is none: a person merges each change then anyway")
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
	return checkEpics(s.Epics)
}

// checkEpics checks a problem's epics.
func checkEpics(epics []Epic) error {
	if len(epics) > MaxEpics {
		return fmt.Errorf("spec.epics has %d epics: keep it to %d", len(epics), MaxEpics)
	}
	names, of := map[string]bool{}, map[string]string{}
	for i, e := range epics {
		if len(e.Name) > 63 || !nameRE.MatchString(e.Name) {
			return fmt.Errorf("spec.epics[%d].name %q must be lowercase letters, digits and dashes", i, e.Name)
		}
		if names[e.Name] {
			return fmt.Errorf("spec.epics has two epics called %s", e.Name)
		}
		names[e.Name] = true
		at := "spec.epics, " + e.Name + ": "
		if e.Title == "" {
			return errors.New(at + "title is required: the goal in a few words")
		}
		if err := checkField(at+"title", e.Title, MaxTitle); err != nil {
			return err
		}
		if n := utf8.RuneCountInString(e.Description); n > MaxEpicWords {
			return fmt.Errorf("%sdescription is %d characters: keep it to %d", at, n, MaxEpicWords)
		}
		if len(e.Tasks) > MaxEpicTasks {
			return fmt.Errorf("%sit has %d tasks: keep it to %d", at, len(e.Tasks), MaxEpicTasks)
		}
		for _, t := range e.Tasks {
			if err := CheckTaskName(t); err != nil {
				return fmt.Errorf("%stasks: %w", at, err)
			}
			switch other, taken := of[t]; {
			case taken && other == e.Name:
				return fmt.Errorf("%stasks names %s twice", at, t)
			case taken:
				return fmt.Errorf("spec.epics has task %s in both %s and %s: a task belongs to one epic at most", t, other, e.Name)
			}
			of[t] = e.Name
		}
	}
	return nil
}

// Whose tokens count against a problem's budget, by spec.budgetCounts.
const (
	CountsEveryone = "everyone"
	CountsOwner    = "owner"
)

// BudgetSpan is how far back a budget counts that is for each day, week or month, by
// spec.budgetPer, and how to say that after "in the last" or "in any". It is 0 for
// anything else.
func BudgetSpan(per string) (span time.Duration, words string) {
	const day = 24 * time.Hour
	switch per {
	case "day":
		return day, "24 hours"
	case "week":
		return 7 * day, "7 days"
	case "month":
		return 30 * day, "30 days"
	}
	return 0, ""
}

// The job that keeps such a branch has two more next to it (issue #669): what it is
// about to put there, while the CI tests that, and what the next release brings.
const (
	NextSuffix    = "-next"
	ReleaseSuffix = "-release"
)

// ReleaseLink is where a person opens the pull request that releases what a branch
// holds into another one, the repository's default one if into is empty, or finds it if
// it is open. The job that keeps the branch writes what it brings. Only GitHub has such
// an address, so it is empty for a repository elsewhere.
func ReleaseLink(repository, into, branch string) string {
	name, ok := strings.CutPrefix(strings.TrimSuffix(repository, ".git"), "https://github.com/")
	if !ok || strings.Count(name, "/") != 1 {
		return ""
	}
	if into != "" {
		into += "..."
	}
	q := url.Values{"quick_pull": {"1"}, "title": {"Release from " + branch},
		"body": {"A job writes here what this brings, within a few minutes. Merge it after that."}}
	return "https://github.com/" + name + "/compare/" + into + branch + ReleaseSuffix + "?" + q.Encode()
}

// CheckBranch checks the name of the branch that a problem's hand-ins collect
// on: git takes it, and it reads as nothing but a name, since the desk writes
// it into its instructions to an agent.
func CheckBranch(name string) error {
	if len(name) > MaxBranch || !branchRE.MatchString(name) || strings.HasPrefix(name, "refs/") {
		return fmt.Errorf("%q is not a branch's name, such as beta: at most %d letters, digits, dots, dashes, underscores and slashes", name, MaxBranch)
	}
	for part := range strings.SplitSeq(name, "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") || strings.Contains(part, "..") {
			return fmt.Errorf("%q is a name that git refuses for a branch", name)
		}
	}
	if name == "main" || name == "master" {
		return fmt.Errorf("leave it out for the main branch: %s is where a release takes what collects on this one", name)
	}
	for _, s := range []string{NextSuffix, ReleaseSuffix} {
		if strings.HasSuffix(name, s) {
			return fmt.Errorf("%q could be a branch that belongs to another one, %s: the job that keeps that writes to it", name, strings.TrimSuffix(name, s))
		}
	}
	return nil
}

// checkTitle checks the title of a problem or a task.
func checkTitle(title string) error { return checkField("spec.title", title, MaxTitle) }

// checkField refuses a field's text that is longer than most characters or more than one line.
func checkField(field, text string, most int) error {
	if n := utf8.RuneCountInString(text); n > most {
		return fmt.Errorf("%s is %d characters: keep it to %d", field, n, most)
	}
	if text != strings.TrimSpace(text) || strings.ContainsFunc(text, unicode.IsControl) || Hides(text) {
		return fmt.Errorf("%s %q must be one line, with no spaces around it", field, text)
	}
	return nil
}
