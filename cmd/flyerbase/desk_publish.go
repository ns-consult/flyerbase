package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"path"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/desk"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// publishedTasks is what publish prints with -json.
type publishedTasks struct {
	Problem string `json:"problem"`
	// Items are the tasks that an item file asks for.
	Items     []desk.Added     `json:"items,omitempty"`
	Published []desk.Published `json:"published"`
	// Newer are the tasks that have a newer spec on the desk than in the
	// repository: whoever wrote it needn't bring it here.
	Newer   []string      `json:"newer,omitempty"`
	Refused []refusedTask `json:"refused,omitempty"`
	// NotOpen says the desk has no such problem, with -if-open.
	NotOpen bool `json:"notOpen,omitempty"`
}

type refusedTask struct {
	Task string `json:"task"`
	Why  string `json:"why"`
}

// taskVersion is what a task's directory has: what a person asked for, the
// task's spec and locked tests, or both.
type taskVersion struct {
	task  string
	item  *problems.Item
	body  string // empty while nobody has written the task's tests
	files map[string]string
}

// publishing sends tasks to the desk, one call after the other, and keeps
// what came of each.
type publishing struct {
	call func(tool string, in, out any) error
	// named says that the person named the tasks, one by one.
	named bool
	// tokens is what it took to write the one version that is sent.
	tokens int64
	calls  int
	out    publishedTasks
	// failed is why the rest would fail the same way.
	failed error
}

// send makes one call for a task, and says whether the desk took it.
func (p *publishing) send(task, tool string, in, out any) bool {
	p.calls++
	err := p.call(tool, in, out)
	if err == nil {
		return true
	}
	if !errors.Is(err, errDeskRefused) {
		p.failed = fmt.Errorf("publish task %s: %w", task, err)
		return false
	}
	why := strings.TrimPrefix(err.Error(), errDeskRefused.Error()+": ")
	switch {
	case p.calls == 1 && why == desk.NoProblem(p.out.Problem).Error():
		p.out.NotOpen = true // to every task, so the rest can wait
	case !p.named && strings.HasPrefix(why, desk.ErrReplaced.Error()):
		p.out.Newer = append(p.out.Newer, task)
	default:
		p.out.Refused = append(p.out.Refused, refusedTask{Task: task, Why: why})
	}
	return false
}

// task sends what a task's directory has: what it asks for first, since its
// tests are for that.
func (p *publishing) task(v taskVersion) {
	if v.item != nil {
		var a desk.Added
		if !p.send(v.task, desk.ToolAdd, desk.AddIn{Problem: p.out.Problem, Title: v.item.Title, Wants: v.item.Wants, Task: v.task}, &a) {
			return
		}
		p.out.Items = append(p.out.Items, a)
	}
	if v.body != "" {
		var done desk.Published
		if p.send(v.task, desk.ToolPublish, desk.PublishIn{Problem: p.out.Problem, Spec: v.body, Files: v.files, Tokens: p.tokens}, &done) {
			p.out.Published = append(p.out.Published, done)
		}
	}
}

// publish puts a problem's tasks on the desk as the repository has them. It
// reads and checks them all before it sends the first, so a mistake in one
// leaves none published, and a task the desk refuses doesn't hold up the
// rest. With -spec it publishes one version from wherever it was written.
func (d *deskCLI) publish(args []string) error {
	set, cfgFlag := d.flags("publish")
	asJSON := set.Bool("json", false, "print what was published as JSON")
	problem := set.String("problem", "", "the problem")
	repo := set.String("repo", "", "the repository that has the problem's tasks (default .)")
	specFile := set.String("spec", "", "publish this spec file and its tests, wherever they are, instead of what the repository has")
	tokens := set.Int64("tokens", 0, "with -spec, the tokens you have spent on writing it, by your own count")
	tokenFile := set.String("token-file", "", "publish as yourself, with your own Flyerbase token from this file, - for stdin")
	workloadFile := set.String("workload-token-file", "", "publish as a house agent, with its workload token from this file, - for stdin")
	authURL := set.String("auth", "", "the Auth API that takes the workload token")
	deskURL := set.String("desk", "", "the desk (default: the one your agent signed in to)")
	ifOpen := set.Bool("if-open", false, "say so and change nothing, instead of failing, while the problem isn't open on the desk")
	if err := set.Parse(args); err != nil {
		return err
	}
	switch {
	case *problem == "":
		return errors.New("-problem is required")
	case *tokenFile != "" && *workloadFile != "":
		return errors.New("publish as yourself with -token-file, or as a house agent with -workload-token-file, not both")
	case (*workloadFile == "") != (*authURL == ""):
		return errors.New("-workload-token-file and -auth go together")
	case *deskURL != "" && *tokenFile == "" && *workloadFile == "":
		return errors.New("your agent publishes to the desk it signed in to: leave out -desk, or give a token with -token-file or -workload-token-file")
	case *specFile != "" && (*repo != "" || set.NArg() > 0):
		return errors.New("-spec names the one version to publish: leave out -repo and the tasks")
	case *tokens != 0 && *specFile == "":
		return errors.New("-tokens is what one version took you: name its spec file with -spec")
	}
	var (
		versions []taskVersion
		err      error
	)
	if *specFile != "" {
		versions, err = specVersion(*specFile, *problem)
	} else {
		versions, err = taskVersions(cmpOr(*repo, "."), *problem, set.Args())
	}
	if err != nil {
		return err
	}
	config, _, err := d.configPath(*cfgFlag)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	p := publishing{named: set.NArg() > 0 || *specFile != "", tokens: *tokens, out: publishedTasks{Problem: *problem, Published: []desk.Published{}}}
	switch {
	case *tokenFile != "":
		token, err := d.secret(*tokenFile, "", "Flyerbase token")
		if err != nil {
			return err
		}
		endpoint, err := d.lockingDesk(config, *deskURL)
		if err != nil {
			return err
		}
		p.call = func(tool string, in, out any) error { return d.callAs(ctx, endpoint, token, tool, in, out) }
	case *workloadFile != "":
		endpoint, err := deskEndpoint(*deskURL)
		if err != nil {
			return err
		}
		token, err := d.workloadToken(ctx, *authURL, *workloadFile)
		if err != nil {
			return err
		}
		p.call = func(tool string, in, out any) error { return d.callAs(ctx, endpoint, token, tool, in, out) }
	default:
		p.call = func(tool string, in, out any) error { return d.callDesk(ctx, config, "", tool, in, out) }
	}

	for _, v := range versions {
		if p.task(v); p.failed != nil || p.out.NotOpen {
			break
		}
	}
	out := p.out
	if p.failed != nil && len(out.Items)+len(out.Published)+len(out.Newer)+len(out.Refused) == 0 {
		return p.failed
	}
	if out.NotOpen {
		how := "its owner opens it with flyerbase desk open -problem " + *problem
		if !*ifOpen {
			return fmt.Errorf("%w: problem %s isn't open on it: %s", errDeskRefused, *problem, how)
		}
		if !*asJSON {
			_, err := fmt.Fprintf(d.stdout, "Published nothing: problem %s isn't open on the desk yet, and %s.\n", printable(*problem, false), printable(how, false))
			return err
		}
	}
	if *asJSON {
		err = d.printJSON(out)
	} else {
		err = d.printPublished(out)
	}
	switch {
	case p.failed != nil:
		return p.failed
	case err != nil:
		return err
	case len(out.Refused) > 0:
		return fmt.Errorf("%w %d of %d tasks", errDeskRefused, len(out.Refused), len(versions))
	}
	return nil
}

// taskVersions reads the named tasks of a problem from the repository, or
// all of them, and says everything that is wrong with them at once.
func taskVersions(repo, problem string, tasks []string) ([]taskVersion, error) {
	var dirs []string
	for _, t := range tasks {
		dirs = append(dirs, problems.TasksDir+"/"+problem+"/"+t)
	}
	if len(tasks) == 0 {
		var err error
		if dirs, err = problems.TaskDirs(repo, problem); err != nil {
			return nil, err
		}
		if len(dirs) == 0 {
			return nil, fmt.Errorf("%s/%s has no tasks", problems.TasksDir, problem)
		}
	}
	var (
		versions []taskVersion
		wrong    []error
	)
	for _, dir := range dirs {
		v, err := taskIn(repo, dir)
		if err != nil {
			wrong = append(wrong, err)
			continue
		}
		versions = append(versions, v)
	}
	if len(wrong) > 0 {
		return nil, errors.Join(wrong...)
	}
	return versions, nil
}

// specVersion reads a spec file and its tests, wherever they are.
func specVersion(file, problem string) ([]taskVersion, error) {
	l, err := problems.Load(file)
	if err == nil && l.Spec.Problem != problem {
		err = fmt.Errorf("%w %s: it is for problem %q, not %q", problems.ErrSpec, file, l.Spec.Problem, problem)
	}
	v := taskVersion{task: l.Metadata.Name}
	if err == nil {
		v.body, v.files, err = l.Version()
	}
	if err != nil {
		return nil, fmt.Errorf("%w\nflyerbase problems pin -spec %s puts the hashes of its tests into it, and says what else is wrong", err, file)
	}
	return []taskVersion{v}, nil
}

// taskIn reads a task's directory. One that only asks for something has no
// spec.
func taskIn(repo, dir string) (taskVersion, error) {
	item, err := problems.LoadItem(repo, dir)
	v := taskVersion{task: path.Base(dir), item: item}
	if (item != nil || err != nil) && !problems.HasSpec(repo, dir) {
		return v, err
	}
	l, lerr := problems.LoadTaskDir(repo, dir)
	if lerr == nil {
		v.body, v.files, lerr = l.Version()
	}
	return v, errors.Join(err, lerr)
}

// workloadToken trades a workload's own token, such as the one a CI job
// gets from its platform, for the token of the agent the Auth API knows it
// as.
func (d *deskCLI) workloadToken(ctx context.Context, authURL, file string) (string, error) {
	au, err := secureURL("-auth", authURL)
	if err != nil {
		return "", err
	}
	own, err := d.secret(file, "", "workload token")
	if err != nil {
		return "", err
	}
	t, err := d.exchange(ctx, strings.TrimSuffix(au.String(), "/"), url.Values{
		"grant_type": {auth.GrantTokenExchange}, "subject_token": {own}, "subject_token_type": {auth.TokenTypeJWT},
	})
	if err != nil {
		return "", fmt.Errorf("trade the workload token: %w", err)
	}
	return t.AccessToken, nil
}

func (d *deskCLI) printPublished(out publishedTasks) error {
	problem := printable(out.Problem, false)
	tw := tabwriter.NewWriter(d.stdout, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "TASK\tNOW\tSPEC\tTITLE")
	row := func(task, now, spec, title string) {
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", printable(task, false), now, printable(spec, false), printable(title, false))
	}
	items, specs := 0, 0
	for _, a := range out.Items {
		// One that the desk had already is worth a line only if nothing else
		// says how its task stands.
		hasSpec := slices.ContainsFunc(out.Published, func(p desk.Published) bool { return p.Task == a.Task }) || slices.Contains(out.Newer, a.Task) ||
			slices.ContainsFunc(out.Refused, func(r refusedTask) bool { return r.Task == a.Task })
		switch {
		case a.New:
			row(a.Task, "new item", "-", a.Title)
		case !hasSpec:
			row(a.Task, "no change", "-", a.Title)
		}
		if a.New && !hasSpec {
			items++
		}
	}
	for _, p := range out.Published {
		now := "no change"
		switch {
		case p.NewTask:
			now = "new task"
		case p.New:
			now = "new version"
		}
		if p.New {
			specs++
		}
		row(p.Task, now, p.Spec, p.Title)
	}
	for _, task := range out.Newer {
		row(task, "newer on the desk", "-", "")
	}
	for _, r := range out.Refused {
		row(r.Task, "refused", "-", r.Why)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if items > 0 {
		if _, err := fmt.Fprintf(d.stdout, "\n%d new %s for someone to write its tests.\n", items, plural(items, "item waits", "items wait")); err != nil {
			return err
		}
	}
	if specs > 0 {
		if _, err := fmt.Fprintf(d.stdout, "\n%d new %s for a lock assistant's attack, then the checker's card, then a lock: flyerbase desk locks -problem %s\n",
			specs, plural(specs, "spec waits", "specs wait"), problem); err != nil {
			return err
		}
	}
	for _, p := range out.Published {
		if p.Released {
			if _, err := fmt.Fprintf(d.stdout, "\nThat was your lease on task %s, to write its tests: it has ended.\n", printable(p.Task, false)); err != nil {
				return err
			}
		}
	}
	return nil
}
