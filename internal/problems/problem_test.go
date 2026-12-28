package problems

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
)

func validProblem() Problem {
	leases, attempts, budget, attacks := int64(MaxMaxLeases), int64(MaxMaxAttempts), int64(MaxBudget), int64(MaxLockAfter)
	return Problem{
		TypeMeta: v1alpha1.TypeMeta{APIVersion: APIVersion, Kind: KindProblem},
		Metadata: v1alpha1.ObjectMeta{Name: "calc"},
		Spec: ProblemSpec{
			Title:       strings.Repeat("é", MaxTitle),
			Description: strings.Repeat("é", MaxDescription),
			Repository:  "https://git.example.com:8443/acme/calc.go",
			Branch:      "team_a/beta-2.x",
			Visibility:  VisibilityPublic,
			HouseAgents: []string{"planner", "lock-assistant", "client:claude-code:bob"},
			MaxLeases:   &leases, MaxAttempts: &attempts, Budget: &budget, BudgetPer: "month", BudgetCounts: "owner",
			LockAfterAttacks: &attacks, CloseGaps: true,
			Epics: []Epic{{Name: "sums", Title: strings.Repeat("é", MaxTitle), Description: strings.Repeat("é", MaxEpicWords), Tasks: []string{"add", "take-away"}}, {Name: "later", Title: "Later"}},
		},
	}
}

func problemBytes(t *testing.T, p Problem) []byte {
	t.Helper()
	b, err := yaml.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestParseProblem(t *testing.T) {
	// Every limit is one a problem may reach.
	want := validProblem()
	if p, err := ParseProblem("problem.yaml", problemBytes(t, want)); err != nil || !reflect.DeepEqual(p, want) {
		t.Fatalf("parsed %+v, %v", p, err)
	}
	one := int64(1)
	want.Spec.MaxLeases, want.Spec.MaxAttempts, want.Spec.Budget = &one, &one, &one
	if p, err := ParseProblem("problem.yaml", problemBytes(t, want)); err != nil || !reflect.DeepEqual(p, want) {
		t.Fatalf("parsed %+v, %v", p, err)
	}
	// Only the name and the title are needed, and then members read it.
	p, err := ParseProblem("problem.yaml", []byte("{apiVersion: flyerbase.dev/v1alpha1, kind: Problem, metadata: {name: calc}, spec: {title: Add}}"))
	if err != nil || !reflect.DeepEqual(p.Spec, ProblemSpec{Title: "Add", Visibility: VisibilityMembers}) {
		t.Fatalf("the least a problem says: %+v, %v", p, err)
	}

	zero, less := int64(0), int64(-1)
	over := func(n int64) *int64 { n++; return &n }
	for _, c := range []struct {
		name, want string
		edit       func(*Problem)
	}{
		{"a task's kind", "want apiVersion flyerbase.dev/v1alpha1 and kind Problem", func(p *Problem) { p.Kind = Kind }},
		{"another API version", "want apiVersion", func(p *Problem) { p.APIVersion = "v1" }},
		{"a bad name", "metadata.name", func(p *Problem) { p.Metadata.Name = "The Roadmap" }},
		{"a long name", "metadata.name", func(p *Problem) { p.Metadata.Name = strings.Repeat("a", 64) }},
		{"no title", "spec.title is required", func(p *Problem) { p.Spec.Title = "" }},
		{"a long title", "spec.title is 121 characters: keep it to 120", func(p *Problem) { p.Spec.Title += "é" }},
		{"a title of two lines", "must be one line", func(p *Problem) { p.Spec.Title = "Add\nnumbers" }},
		{"a long description", "spec.description is 4001 characters: keep it to 4000", func(p *Problem) { p.Spec.Description += "é" }},
		{"an http repository", "spec.repository", func(p *Problem) { p.Spec.Repository = "http://github.com/acme/app" }},
		{"a repository with a query", "spec.repository", func(p *Problem) { p.Spec.Repository = "https://github.com/acme/app?x=1" }},
		{"a long repository", "spec.repository", func(p *Problem) {
			p.Spec.Repository = "https://github.com/" + strings.Repeat("a", MaxRepositoryURL-18)
		}},
		{"a branch with a space", `spec.branch: "the beta" is not a branch's name, such as beta`, func(p *Problem) { p.Spec.Branch = "the beta" }},
		{"a branch as a ref", "is not a branch's name", func(p *Problem) { p.Spec.Branch = "refs/heads/beta" }},
		{"a branch that reads as a flag", "is not a branch's name", func(p *Problem) { p.Spec.Branch = "--beta" }},
		{"a long branch", "is not a branch's name", func(p *Problem) { p.Spec.Branch = strings.Repeat("b", MaxBranch+1) }},
		{"a branch with a hidden part", "is a name that git refuses", func(p *Problem) { p.Spec.Branch = "team/.beta" }},
		{"a branch with an empty part", "is a name that git refuses", func(p *Problem) { p.Spec.Branch = "team//beta" }},
		{"a branch that is a range", "is a name that git refuses", func(p *Problem) { p.Spec.Branch = "beta..main" }},
		{"a branch that is a lock file", "is a name that git refuses", func(p *Problem) { p.Spec.Branch = "beta.lock/x" }},
		{"the main branch", "spec.branch: leave it out for the main branch", func(p *Problem) { p.Spec.Branch = "main" }},
		{"the main branch's old name", "leave it out for the main branch", func(p *Problem) { p.Spec.Branch = "master" }},
		{"a branch that is tested before another", `"beta-next" could be a branch that belongs to another one, beta`, func(p *Problem) { p.Spec.Branch = "beta-next" }},
		{"a branch that a release comes from", `"team/beta-release" could be a branch that belongs to another one, team/beta`, func(p *Problem) { p.Spec.Branch = "team/beta-release" }},
		{"a branch of no repository", "which spec.repository has to name", func(p *Problem) { p.Spec.Repository = "" }},
		{"another visibility", "must be members or public", func(p *Problem) { p.Spec.Visibility = "secret" }},
		{"no leases", "spec.maxLeases is 0: want 1 to 50, or leave it out", func(p *Problem) { p.Spec.MaxLeases = &zero }},
		{"too many leases", "spec.maxLeases is 51", func(p *Problem) { p.Spec.MaxLeases = over(MaxMaxLeases) }},
		{"no attempts", "spec.maxAttempts is 0: want 1 to 100", func(p *Problem) { p.Spec.MaxAttempts = &zero }},
		{"too many attempts", "spec.maxAttempts is 101", func(p *Problem) { p.Spec.MaxAttempts = over(MaxMaxAttempts) }},
		{"a budget of nothing", "spec.budget is 0: want 1 to 1000000000000, or leave it out", func(p *Problem) { p.Spec.Budget = &zero }},
		{"a budget below nothing", "spec.budget is -1", func(p *Problem) { p.Spec.Budget = &less }},
		{"too large a budget", "spec.budget is 1000000000001", func(p *Problem) { p.Spec.Budget = over(MaxBudget) }},
		{"a budget for each year", `spec.budgetPer "year" must be day, week or month, or leave it out`, func(p *Problem) { p.Spec.BudgetPer = "year" }},
		{"what renews isn't there", "spec.budgetPer says how often spec.budget renews, and there is none", func(p *Problem) { p.Spec.Budget = nil }},
		{"a budget that counts somebody's", `spec.budgetCounts "members" must be everyone or owner`, func(p *Problem) { p.Spec.BudgetCounts = "members" }},
		{"what counts against nothing", "spec.budgetCounts says whose tokens count against spec.budget, and there is none", func(p *Problem) { p.Spec.Budget, p.Spec.BudgetPer = nil, "" }},
		{"no attacks", "spec.lockAfterAttacks is 0: want 1 to 10, or leave it out", func(p *Problem) { p.Spec.LockAfterAttacks = &zero }},
		{"too many attacks", "spec.lockAfterAttacks is 11", func(p *Problem) { p.Spec.LockAfterAttacks = over(MaxLockAfter) }},
		{"gaps to close after no attack", "spec.closeGaps says what follows the last of spec.lockAfterAttacks attacks, and that isn't set", func(p *Problem) { p.Spec.LockAfterAttacks = nil }},
		{"members' changes kept off no branch", "spec.holdMembers keeps members' changes off spec.branch until the owner has looked at them, and there is none", func(p *Problem) { p.Spec.Branch, p.Spec.HoldMembers = "", true }},
		{"a house agent with a space", "is not an agent's name", func(p *Problem) { p.Spec.HouseAgents = []string{"the planner"} }},
		{"a house agent with a long name", "is not an agent's name", func(p *Problem) { p.Spec.HouseAgents = []string{strings.Repeat("a", 129)} }},
		{"an epic without a name", `spec.epics[1].name "" must be lowercase letters`, func(p *Problem) { p.Spec.Epics[1].Name = "" }},
		{"an epic with a long name", "spec.epics[1].name", func(p *Problem) { p.Spec.Epics[1].Name = strings.Repeat("e", 64) }},
		{"two epics of one name", "spec.epics has two epics called sums", func(p *Problem) { p.Spec.Epics[1].Name = "sums" }},
		{"an epic without a title", "spec.epics, later: title is required", func(p *Problem) { p.Spec.Epics[1].Title = "" }},
		{"an epic with a long title", "spec.epics, later: title is 121 characters: keep it to 120", func(p *Problem) { p.Spec.Epics[1].Title = strings.Repeat("e", MaxTitle+1) }},
		{"an epic with two lines as its title", "must be one line", func(p *Problem) { p.Spec.Epics[1].Title = "Later\non" }},
		{"an epic with a long description", "spec.epics, later: description is 1001 characters", func(p *Problem) { p.Spec.Epics[1].Description = strings.Repeat("e", MaxEpicWords+1) }},
		{"an epic with a task that has no name", "spec.epics, later: tasks: \"Add it\" is not a task's name", func(p *Problem) { p.Spec.Epics[1].Tasks = []string{"Add it"} }},
		{"a task twice in an epic", "spec.epics, sums: tasks names add twice", func(p *Problem) { p.Spec.Epics[0].Tasks = []string{"add", "add"} }},
		{"a task in two epics", "spec.epics has task add in both sums and later: a task belongs to one epic at most", func(p *Problem) { p.Spec.Epics[1].Tasks = []string{"add"} }},
		{"an epic with too many tasks", "spec.epics, later: it has 201 tasks: keep it to 200", func(p *Problem) { p.Spec.Epics[1].Tasks = make([]string, MaxEpicTasks+1) }},
		{"too many epics", "spec.epics has 51 epics: keep it to 50", func(p *Problem) { p.Spec.Epics = make([]Epic, MaxEpics+1) }},
		{"a house agent twice", "spec.houseAgents names planner twice", func(p *Problem) { p.Spec.HouseAgents = []string{"planner", "lead", "planner"} }},
	} {
		p := validProblem()
		c.edit(&p)
		if got, err := ParseProblem("roadmap.yaml", problemBytes(t, p)); !errors.Is(err, ErrProblem) || !strings.Contains(err.Error(), "problem file roadmap.yaml: ") || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %+v, %v, want ErrProblem saying %q", c.name, got, err, c.want)
		}
	}
	good := string(problemBytes(t, validProblem()))
	for name, file := range map[string]string{
		`unknown field "owner"`: good + "  owner: nora\n",
		"NUL character":         good + "# \x00\n",
		"isn't UTF-8 text":      good + "# \xff\n",
		"it is 65537 bytes":     good + "#" + strings.Repeat("x", MaxProblemBytes-len(good)),
	} {
		if _, err := ParseProblem("problem.yaml", []byte(file)); !errors.Is(err, ErrProblem) || !strings.Contains(err.Error(), name) {
			t.Errorf("want ErrProblem saying %q, got %v", name, err)
		}
	}
	if _, err := ParseProblem("problem.yaml", []byte(good+"#"+strings.Repeat("x", MaxProblemBytes-len(good)-1))); err != nil {
		t.Errorf("the largest file: %v", err)
	}
}

func TestBudgetSpan(t *testing.T) {
	for per, want := range map[string]struct {
		hours int
		words string
	}{"day": {24, "24 hours"}, "week": {168, "7 days"}, "month": {720, "30 days"}, "year": {}, "": {}} {
		if span, words := BudgetSpan(per); span != time.Duration(want.hours)*time.Hour || words != want.words {
			t.Errorf("%q: %s, %q", per, span, words)
		}
	}
}

func TestLoadProblem(t *testing.T) {
	repo := t.TempDir()
	write := func(dir string, b []byte) {
		t.Helper()
		d := filepath.Join(repo, "problems", dir)
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, ProblemFile), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	b := problemBytes(t, validProblem())
	write("calc", b)
	write("maths", b)
	write("bad", []byte("spec: {}\n"))
	if p, raw, err := LoadProblem(repo, "calc"); err != nil || p.Metadata.Name != "calc" || string(raw) != string(b) {
		t.Fatalf("loaded %+v, %q, %v", p, raw, err)
	}
	for problem, want := range map[string]string{
		"maths":   `names problem "calc", but its directory says "maths"`,
		"bad":     "want apiVersion",
		"../calc": `"../calc" is not a problem's name`,
		"":        `"" is not a problem's name`,

		strings.Repeat("a", 64): "is not a problem's name",
	} {
		if _, _, err := LoadProblem(repo, problem); !errors.Is(err, ErrProblem) || !strings.Contains(err.Error(), want) {
			t.Errorf("problem %q: %v, want ErrProblem saying %q", problem, err, want)
		}
	}
	if _, _, err := LoadProblem(repo, "none"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("no file: %v", err)
	}
}

// Only a repository on GitHub has a page where a person opens a pull request.
func TestReleaseLink(t *testing.T) {
	const at = "https://github.com/acme/app/compare/"
	const says = "?body=A+job+writes+here+what+this+brings%2C+within+a+few+minutes.+Merge+it+after+that.&quick_pull=1&title=Release+from+"
	for _, tc := range []struct{ repository, into, branch, want string }{
		{"https://github.com/acme/app", "", "beta", at + "beta-release" + says + "beta"},
		{"https://github.com/acme/app.git", "main", "beta", at + "main...beta-release" + says + "beta"},
		{"https://github.com/acme/app", "", "teams/a.b", at + "teams/a.b-release" + says + "teams%2Fa.b"},
		{"https://github.com/acme", "", "beta", ""},
		{"https://github.com/acme/app/tree", "", "beta", ""},
		{"https://github.example.com/acme/app", "", "beta", ""},
		{"https://git.example.com/acme/app", "", "beta", ""},
		{"", "", "beta", ""},
	} {
		if got := ReleaseLink(tc.repository, tc.into, tc.branch); got != tc.want {
			t.Errorf("of %s in %q into %q: %q, want %q", tc.branch, tc.repository, tc.into, got, tc.want)
		}
	}
}

// This repository's own problems, which problems-publish.yml puts on the
// public desk, are ones the desk takes.
func TestThisRepositorysProblems(t *testing.T) {
	repo := filepath.Join("..", "..")
	dirs, err := os.ReadDir(filepath.Join(repo, TasksDir))
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range dirs {
		if _, _, err := LoadProblem(repo, d.Name()); err != nil {
			t.Error(err)
		}
		tasks, err := TaskDirs(repo, d.Name())
		if err != nil {
			t.Error(err)
		}
		for _, task := range tasks {
			if _, err := LoadItem(repo, task); err != nil {
				t.Error(err)
			}
			if !HasSpec(repo, task) {
				continue // nobody has written its tests yet
			}
			l, err := LoadTaskDir(repo, task)
			if err == nil {
				_, _, err = l.Version()
			}
			if err != nil {
				t.Error(err)
			}
		}
	}
}
