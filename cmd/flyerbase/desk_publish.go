package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/desk"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// publishedTasks is what publish prints with -json.
type publishedTasks struct {
	Problem   string           `json:"problem"`
	Published []desk.Published `json:"published"`
	Refused   []refusedTask    `json:"refused,omitempty"`
	// NotOpen says the desk has no such problem, with -if-open.
	NotOpen bool `json:"notOpen,omitempty"`
}

type refusedTask struct {
	Task string `json:"task"`
	Why  string `json:"why"`
}

// taskVersion is a task's spec and locked tests, as its directory has them.
type taskVersion struct {
	task, body string
	files      map[string]string
}

// publish puts a problem's tasks on the desk as the repository has them. It
// reads and checks them all before it sends the first, so a mistake in one
// leaves none published, and a task the desk refuses doesn't hold up the
// rest.
func (d *deskCLI) publish(args []string) error {
	set, cfgFlag := d.flags("publish")
	asJSON := set.Bool("json", false, "print what was published as JSON")
	problem := set.String("problem", "", "the problem")
	repo := set.String("repo", ".", "the repository that has the problem's tasks")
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
	}
	versions, err := taskVersions(*repo, *problem, set.Args())
	if err != nil {
		return err
	}
	path, _, err := d.configPath(*cfgFlag)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	var call func(in, out any) error
	switch {
	case *tokenFile != "":
		token, err := d.secret(*tokenFile, "", "Flyerbase token")
		if err != nil {
			return err
		}
		endpoint, err := d.lockingDesk(path, *deskURL)
		if err != nil {
			return err
		}
		call = func(in, out any) error { return d.callAs(ctx, endpoint, token, desk.ToolPublish, in, out) }
	case *workloadFile != "":
		endpoint, err := deskEndpoint(*deskURL)
		if err != nil {
			return err
		}
		token, err := d.workloadToken(ctx, *authURL, *workloadFile)
		if err != nil {
			return err
		}
		call = func(in, out any) error { return d.callAs(ctx, endpoint, token, desk.ToolPublish, in, out) }
	default:
		call = func(in, out any) error { return d.callDesk(ctx, path, "", desk.ToolPublish, in, out) }
	}

	out := publishedTasks{Problem: *problem, Published: []desk.Published{}}
	var failed error
	for i, v := range versions {
		var p desk.Published
		err := call(desk.PublishIn{Problem: *problem, Spec: v.body, Files: v.files}, &p)
		if errors.Is(err, errDeskRefused) {
			why := strings.TrimPrefix(err.Error(), errDeskRefused.Error()+": ")
			if i == 0 && why == desk.NoProblem(*problem).Error() {
				out.NotOpen = true // to every task, so the rest can wait
				break
			}
			out.Refused = append(out.Refused, refusedTask{Task: v.task, Why: why})
			continue
		}
		if err != nil {
			// The rest would fail the same way.
			failed = fmt.Errorf("publish task %s: %w", v.task, err)
			break
		}
		out.Published = append(out.Published, p)
	}
	if failed != nil && len(out.Published)+len(out.Refused) == 0 {
		return failed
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
	case failed != nil:
		return failed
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
		l, err := problems.LoadTaskDir(repo, dir)
		if err != nil {
			wrong = append(wrong, err)
			continue
		}
		body, files, err := l.Version()
		if err != nil {
			wrong = append(wrong, err)
			continue
		}
		versions = append(versions, taskVersion{task: l.Metadata.Name, body: body, files: files})
	}
	if len(wrong) > 0 {
		return nil, errors.Join(wrong...)
	}
	return versions, nil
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
	waits := 0
	for _, p := range out.Published {
		now := "no change"
		switch {
		case p.NewTask:
			now = "new task"
		case p.New:
			now = "new version"
		}
		if p.New {
			waits++
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", printable(p.Task, false), now, printable(p.Spec, false), printable(p.Title, false))
	}
	for _, r := range out.Refused {
		_, _ = fmt.Fprintf(tw, "%s\trefused\t-\t%s\n", printable(r.Task, false), printable(r.Why, false))
	}
	if err := tw.Flush(); err != nil || waits == 0 {
		return err
	}
	_, err := fmt.Fprintf(d.stdout, "\n%d new %s for a lock assistant's attack, then the checker's card, then a locker: flyerbase desk locks -problem %s\n",
		waits, plural(waits, "spec waits", "specs wait"), problem)
	return err
}
